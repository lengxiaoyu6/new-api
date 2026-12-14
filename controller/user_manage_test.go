package controller

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupManageUserTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	require.NoError(t, i18n.Init())
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousRedisEnabled, previousSecret := common.RedisEnabled, common.SessionSecret
	previousMainDatabaseType, previousLogDatabaseType := common.MainDatabaseType(), common.LogDatabaseType()
	dialect := os.Getenv("TEST_MANAGE_USER_DIALECT")
	if dialect == "" {
		dialect = "sqlite"
	}
	databaseTypes := map[string]common.DatabaseType{
		"sqlite": common.DatabaseTypeSQLite, "mysql": common.DatabaseTypeMySQL, "postgres": common.DatabaseTypePostgreSQL,
	}
	require.Contains(t, databaseTypes, dialect)
	dsn := os.Getenv("TEST_" + strings.ToUpper(dialect) + "_DSN")
	db, _ := newAuditTestDatabase(t, dialect, dsn)
	logDB := db
	if os.Getenv("TEST_MANAGE_USER_SEPARATE_LOG_DB") == "1" {
		logDB, _ = newAuditTestDatabase(t, dialect, dsn)
	}
	model.DB, model.LOG_DB = db, logDB
	common.RedisEnabled = false
	common.SessionSecret = "manage-user-test-secret"
	common.SetDatabaseTypes(databaseTypes[dialect], databaseTypes[dialect])

	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.RedisEnabled, common.SessionSecret = previousRedisEnabled, previousSecret
		common.SetDatabaseTypes(previousMainDatabaseType, previousLogDatabaseType)
		sqlDB, err := db.DB()
		if err == nil {
			_ = sqlDB.Close()
		}
		if logDB != db {
			sqlLogDB, err := logDB.DB()
			if err == nil {
				_ = sqlLogDB.Close()
			}
		}
	})
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.UserSession{}, &model.CasbinRule{}, &model.AuthzRole{}, &model.AuthFlow{}, &model.TwoFA{}, &model.PasskeyCredential{}, &model.UserAccessToken{}, &model.LotteryBalanceCredit{}))
	require.NoError(t, logDB.AutoMigrate(&model.Log{}, &model.AuditLog{}))
	versionQuery := "SELECT version()"
	if dialect == "sqlite" {
		versionQuery = "SELECT sqlite_version()"
	}
	var version string
	require.NoError(t, db.Raw(versionQuery).Scan(&version).Error)
	t.Logf("database: %s %s, separate log database: %v", dialect, version, logDB != db)
	return db
}

func performManageUserRequest(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	return performVerifiedManageUserRequest(t, body, service.AuthIdentity{UserID: 9999}, "")
}

// performVerifiedManageUserRequest drives ManageUser as the root operator from
// a dashboard login session, carrying the step-up proof status or role changes need.
func performVerifiedManageUserRequest(t *testing.T, body string, identity service.AuthIdentity, proof string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/user/manage", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	if proof != "" {
		c.Request.Header.Set("X-Security-Proof", proof)
	}
	c.Set("id", identity.UserID)
	c.Set("role", common.RoleRootUser)
	c.Set("username", "root-operator")
	c.Set("session_id", identity.SessionID)
	c.Set("auth_version", identity.UserAuthVersion)
	c.Set("session_version", identity.SessionVersion)
	c.Set(common.RequestIdKey, "quota-test-request")
	ManageUser(c)
	return recorder
}

// manageUserProof signs the root operator in and issues a password-method proof
// bound to one ManageUser operation.
func manageUserProof(t *testing.T, db *gorm.DB, operation service.VerificationOperation) (service.AuthIdentity, string) {
	t.Helper()
	operator := createQuotaTestOperator(t, db, common.RoleRootUser)
	require.NoError(t, model.PublishUserAuthCache(operator.Id))
	bundle, err := service.CreateLoginSession(operator.Id, "password", "127.0.0.1", "manage-user-test")
	require.NoError(t, err)
	identity, err := service.ParseAccessToken(bundle.AccessToken)
	require.NoError(t, err)
	binding, err := service.BindVerificationOperation(operation)
	require.NoError(t, err)
	proof, _, err := service.IssueSecurityProof(identity, service.VerificationMethodPassword, binding)
	require.NoError(t, err)
	return identity, proof
}

func TestManageUserDisableAdvancesAuthVersionOnceAndRevokesSession(t *testing.T) {
	db := setupManageUserTestDB(t)
	now := time.Now().Unix()
	user := model.User{
		Username: "managed-disable-user", Password: "password", Role: common.RoleCommonUser,
		Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1,
	}
	require.NoError(t, db.Create(&user).Error)
	require.NoError(t, db.Create(&model.UserSession{
		SID: "managed-disable-session", UserID: user.Id, Version: 1, UserAuthVersion: 1,
		Status: model.UserSessionStatusActive, RefreshHash: "refresh-hash", LoginMethod: "password",
		LastActiveAt: now, ExpiresAt: now + 3600,
	}).Error)

	identity, proof := manageUserProof(t, db, service.VerificationOperation{Scope: service.VerificationScopeAdminUserManage, Context: []byte(fmt.Sprintf(`{"user_id":%d,"action":"disable"}`, user.Id))})
	recorder := performVerifiedManageUserRequest(t, fmt.Sprintf(`{"id":%d,"action":"disable"}`, user.Id), identity, proof)
	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Contains(t, recorder.Body.String(), `"success":true`)

	var updated model.User
	require.NoError(t, db.First(&updated, user.Id).Error)
	assert.Equal(t, common.UserStatusDisabled, updated.Status)
	assert.EqualValues(t, 2, updated.AuthVersion)
	var session model.UserSession
	require.NoError(t, db.First(&session, "sid = ?", "managed-disable-session").Error)
	assert.Equal(t, model.UserSessionStatusRevoked, session.Status)
}

func TestManageUserDemoteAdvancesAuthVersionAndRevokesSessionsOnce(t *testing.T) {
	db := setupManageUserTestDB(t)
	previousMaster := common.IsMasterNode
	common.IsMasterNode = false
	t.Cleanup(func() { common.IsMasterNode = previousMaster })
	require.NoError(t, authz.Init(db))

	now := time.Now().Unix()
	user := model.User{
		Username: "managed-demote-user", Password: "password", Role: common.RoleAdminUser,
		Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1,
	}
	require.NoError(t, db.Create(&user).Error)
	for _, sid := range []string{"managed-demote-session-one", "managed-demote-session-two"} {
		require.NoError(t, db.Create(&model.UserSession{
			SID: sid, UserID: user.Id, Version: 1, UserAuthVersion: 1,
			Status: model.UserSessionStatusActive, RefreshHash: "refresh-" + sid, LoginMethod: "password",
			LastActiveAt: now, ExpiresAt: now + 3600,
		}).Error)
	}

	sessionUpdateCount := 0
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:count_demote_session_updates", func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "user_sessions" {
			sessionUpdateCount++
		}
	}))

	identity, proof := manageUserProof(t, db, service.VerificationOperation{Scope: service.VerificationScopeAdminUserManage, Context: []byte(fmt.Sprintf(`{"user_id":%d,"action":"demote"}`, user.Id))})
	recorder := performVerifiedManageUserRequest(t, fmt.Sprintf(`{"id":%d,"action":"demote"}`, user.Id), identity, proof)
	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Contains(t, recorder.Body.String(), `"success":true`)

	var updated model.User
	require.NoError(t, db.First(&updated, user.Id).Error)
	assert.Equal(t, common.RoleCommonUser, updated.Role)
	assert.EqualValues(t, 2, updated.AuthVersion)
	var sessions []model.UserSession
	require.NoError(t, db.Where("user_id = ?", user.Id).Order("sid asc").Find(&sessions).Error)
	require.Len(t, sessions, 2)
	for _, session := range sessions {
		assert.Equal(t, model.UserSessionStatusRevoked, session.Status)
		assert.Equal(t, "admin_demote", session.RevokedReason)
	}
	assert.Equal(t, 1, sessionUpdateCount)
}

func TestManageUserDeleteReturnsImmediatelyAndUnknownActionFails(t *testing.T) {
	db := setupManageUserTestDB(t)
	deleted := model.User{
		Username: "managed-delete-user", Password: "password", Role: common.RoleCommonUser,
		Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1, AffCode: "delete-aff",
	}
	require.NoError(t, db.Create(&deleted).Error)

	identity, proof := manageUserProof(t, db, service.VerificationOperation{Scope: service.VerificationScopeAdminUserDelete, Context: []byte(fmt.Sprintf(`{"user_id":%d}`, deleted.Id))})
	recorder := performVerifiedManageUserRequest(t, fmt.Sprintf(`{"id":%d,"action":"delete"}`, deleted.Id), identity, proof)
	assert.Contains(t, recorder.Body.String(), `"success":true`)
	var deletedCount int64
	require.NoError(t, db.Unscoped().Model(&model.User{}).Where("id = ? AND deleted_at IS NOT NULL", deleted.Id).Count(&deletedCount).Error)
	assert.EqualValues(t, 1, deletedCount)

	unchanged := model.User{
		Username: "managed-unknown-user", Password: "password", Role: common.RoleCommonUser,
		Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1, AffCode: "unknown-aff",
	}
	require.NoError(t, db.Create(&unchanged).Error)
	recorder = performManageUserRequest(t, fmt.Sprintf(`{"id":%d,"action":"unknown"}`, unchanged.Id))
	assert.Contains(t, recorder.Body.String(), `"success":false`)
	require.NoError(t, db.First(&unchanged, unchanged.Id).Error)
	assert.EqualValues(t, 1, unchanged.AuthVersion)
	assert.Equal(t, common.UserStatusEnabled, unchanged.Status)
}

func createQuotaTestOperator(t *testing.T, db *gorm.DB, role int) model.User {
	t.Helper()
	if role == 0 {
		role = common.RoleRootUser
	}
	operator := model.User{Id: 9999, Username: "root-operator", Password: "root-operator-hash", Role: role, Status: common.UserStatusEnabled, AuthVersion: 1, AffCode: "root-operator-aff"}
	require.NoError(t, db.Create(&operator).Error)
	return operator
}

func TestAdminGrantLotteryAttemptsAuthorizationAndValidation(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.LotteryActivity{}, &model.LotteryAttemptGrant{}))
	previousMaster, previousSecure := common.IsMasterNode, common.SessionCookieSecure
	common.IsMasterNode, common.SessionCookieSecure = true, true
	t.Cleanup(func() {
		common.IsMasterNode, common.SessionCookieSecure = previousMaster, previousSecure
	})
	require.NoError(t, authz.Init(db))
	require.NoError(t, db.Create(&model.LotteryActivity{Name: model.PaymentLotteryName}).Error)
	operator := createQuotaTestOperator(t, db, common.RoleRootUser)
	target := model.User{Username: "grant-target", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, AuthVersion: 1, AffCode: "grant-target"}
	admin := model.User{Username: "grant-admin", Role: common.RoleAdminUser, Status: common.UserStatusEnabled, AuthVersion: 1, AffCode: "grant-admin"}
	require.NoError(t, db.Create(&target).Error)
	require.NoError(t, db.Create(&admin).Error)
	require.NoError(t, authz.SetUserPermissions(admin.Id, authz.PermissionsMap{authz.ResourceLottery: {authz.ActionOperate: true}}))
	tokens := map[int]string{}
	for _, user := range []model.User{operator, admin, target} {
		require.NoError(t, model.PublishUserAuthCache(user.Id))
		bundle, err := service.CreateLoginSession(user.Id, "password", "127.0.0.1", "grant-test")
		require.NoError(t, err)
		tokens[user.Id] = bundle.AccessToken
	}

	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.POST("/api/lottery/admin/users/:id/attempts", middleware.AdminAuth(),
		middleware.RequirePermission(authz.LotteryOperate), middleware.SessionCookieOriginGuard(), AdminGrantLotteryAttempts)
	for _, test := range []struct {
		name, count, requestID, origin string
		operatorID, targetID, status   int
	}{
		{"root grant", "2", "root-grant", "https://panel.example.com", operator.Id, target.Id, http.StatusOK},
		{"identical retry", "2", "root-grant", "https://panel.example.com", operator.Id, target.Id, http.StatusOK},
		{"changed retry", "3", "root-grant", "https://panel.example.com", operator.Id, target.Id, http.StatusConflict},
		{"zero", "0", "invalid", "https://panel.example.com", operator.Id, target.Id, http.StatusBadRequest},
		{"fraction", "1.5", "invalid", "https://panel.example.com", operator.Id, target.Id, http.StatusOK},
		{"common user", "1", "denied", "https://panel.example.com", target.Id, target.Id, http.StatusForbidden},
		{"anonymous", "1", "denied", "https://panel.example.com", 0, target.Id, http.StatusUnauthorized},
		{"foreign origin", "1", "denied", "https://foreign.example.com", operator.Id, target.Id, http.StatusForbidden},
		{"admin grant", "1", "admin-grant", "https://panel.example.com", admin.Id, target.Id, http.StatusOK},
		{"same role", "1", "denied-role", "https://panel.example.com", admin.Id, admin.Id, http.StatusForbidden},
		{"higher role", "1", "denied-role", "https://panel.example.com", admin.Id, operator.Id, http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"count":%s,"request_id":%q,"reason":"Support"}`, test.count, test.requestID)
			request := httptest.NewRequest(http.MethodPost, fmt.Sprintf("https://panel.example.com/api/lottery/admin/users/%d/attempts", test.targetID), strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Origin", test.origin)
			if token := tokens[test.operatorID]; token != "" {
				request.Header.Set("Authorization", "Bearer "+token)
			}
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, request)
			assert.Equal(t, test.status, response.Code, response.Body.String())
			success := test.name == "root grant" || test.name == "identical retry" || test.name == "admin grant"
			assert.Contains(t, response.Body.String(), fmt.Sprintf(`"success":%t`, success))
		})
	}
	require.NoError(t, authz.SetUserPermissions(admin.Id, authz.PermissionsMap{authz.ResourceLottery: {authz.ActionOperate: false}}))
	request := httptest.NewRequest(http.MethodPost, fmt.Sprintf("https://panel.example.com/api/lottery/admin/users/%d/attempts", target.Id),
		strings.NewReader(`{"count":1,"request_id":"revoked-permission"}`))
	request.Header.Set("Authorization", "Bearer "+tokens[admin.Id])
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "https://panel.example.com")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	assert.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
	var grants []model.LotteryAttemptGrant
	require.NoError(t, db.Where("user_id = ?", target.Id).Order("id asc").Find(&grants).Error)
	require.Len(t, grants, 2)
	assert.Equal(t, 2, grants[0].Remaining)
	assert.Equal(t, 1, grants[1].Remaining)
}

func TestLotteryAttemptHistoryRequiresSessionAndFiltersCurrentUser(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.LotteryActivity{}, &model.LotteryAttemptGrant{}, &model.TopUp{}, &model.SubscriptionOrder{}))
	user := createQuotaTestOperator(t, db, common.RoleCommonUser)
	require.NoError(t, model.PublishUserAuthCache(user.Id))
	_, sessionToken := createAccessTokenTestSession(t, user.Id, "lottery-history-session")
	scopedToken, _ := createScopedAccessToken(t, user.Id, time.Now().Add(time.Hour).Unix(), "wallet:read")
	grants := []model.LotteryAttemptGrant{
		{UserId: user.Id, Count: 1, Remaining: 0, RequestId: "history-private-request", OperatorId: 123, Reason: "Member gift", CreatedAt: 1},
		{UserId: 123, Count: 5, Remaining: 5, RequestId: "history-other-request", OperatorId: 123, Reason: "Other member gift", CreatedAt: 2},
	}
	require.NoError(t, db.Create(&grants).Error)
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.GET("/api/lottery/attempts/history", middleware.UserAuth(), GetLotteryAttemptHistory)
	for _, test := range []struct {
		name, token string
		status      int
	}{
		{"anonymous", "", http.StatusUnauthorized},
		{"access token", scopedToken, http.StatusForbidden},
		{"browser session", sessionToken, http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/api/lottery/attempts/history?user_id=123&p=1&page_size=1", nil)
			if test.token != "" {
				request.Header.Set("Authorization", "Bearer "+test.token)
			}
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, request)
			require.Equal(t, test.status, response.Code, response.Body.String())
			if test.status != http.StatusOK {
				assert.NotContains(t, response.Body.String(), "Member gift")
				return
			}
			var body struct {
				Success bool `json:"success"`
				Data    struct {
					Items    []map[string]any `json:"items"`
					Total    int              `json:"total"`
					Page     int              `json:"page"`
					PageSize int              `json:"page_size"`
				} `json:"data"`
			}
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &body))
			assert.True(t, body.Success)
			assert.Equal(t, 1, body.Data.Total)
			assert.Equal(t, 1, body.Data.Page)
			assert.Equal(t, 1, body.Data.PageSize)
			require.Len(t, body.Data.Items, 1)
			assert.Equal(t, map[string]any{
				"id": float64(grants[0].Id), "source": "admin_grant", "count": float64(1),
				"reason": "Member gift", "created_at": float64(1),
			}, body.Data.Items[0])
		})
	}
}

func TestManageUserQuotaRecordsTopupAndAudit(t *testing.T) {
	oldQuotaPerUnit := common.QuotaPerUnit
	oldPrice := operation_setting.Price
	common.QuotaPerUnit = 500_000
	operation_setting.Price = 7.3
	t.Cleanup(func() {
		common.QuotaPerUnit = oldQuotaPerUnit
		operation_setting.Price = oldPrice
	})
	for _, tc := range []struct {
		name, mode, action, content string
		value, wantQuota            int
		countForLottery             *bool
		wantLotteryCredits          int64
	}{
		{"add", "add", "user.quota_add", "Increased user quota by 500", 500, 1500, nil, 1},
		{"add_without_lottery", "add", "user.quota_add", "Increased user quota by 500", 500, 1500, func() *bool { v := false; return &v }(), 0},
		{"subtract", "subtract", "user.quota_subtract", "Decreased user quota by 500", 500, 500, nil, 0},
		{"override_up", "override", "user.quota_override", "Overrode user quota from 1000 to 1500", 1500, 1500, nil, 0},
		{"override_down", "override", "user.quota_override", "Overrode user quota from 1000 to 500", 500, 500, nil, 0},
		{"override_unchanged", "override", "user.quota_override", "Overrode user quota from 1000 to 1000", 1000, 1000, nil, 0},
		{"override_zero", "override", "user.quota_override", "Overrode user quota from 1000 to 0", 0, 0, nil, 0},
		{"override_negative", "override", "user.quota_override", "Overrode user quota from 1000 to -1", -1, -1, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupManageUserTestDB(t)
			user := model.User{Username: "quota-owner", Role: common.RoleCommonUser, Quota: 1000, AffCode: "quota-owner-aff"}
			require.NoError(t, db.Create(&user).Error)
			createQuotaTestOperator(t, db, common.RoleRootUser)

			body := fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":%q,"value":%d}`, user.Id, tc.mode, tc.value)
			if tc.countForLottery != nil {
				body = fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":%q,"value":%d,"count_for_lottery":%t}`, user.Id, tc.mode, tc.value, *tc.countForLottery)
			}
			recorder := performManageUserRequest(t, body)
			assert.Equal(t, http.StatusOK, recorder.Code)
			require.Contains(t, recorder.Body.String(), `"success":true`)
			require.NoError(t, db.First(&user, user.Id).Error)
			assert.Equal(t, tc.wantQuota, user.Quota)

			var creditCount int64
			require.NoError(t, db.Model(&model.LotteryBalanceCredit{}).Where("user_id = ?", user.Id).Count(&creditCount).Error)
			assert.Equal(t, tc.wantLotteryCredits, creditCount)

			logs, total, err := model.GetAllLogs(model.LogFilter{Type: model.LogTypeTopup}, 0, 20)
			require.NoError(t, err)
			assert.EqualValues(t, 1, total)
			require.Len(t, logs, 1)
			assert.Equal(t, user.Id, logs[0].UserId)
			assert.Equal(t, user.Username, logs[0].Username)
			assert.Equal(t, tc.content, logs[0].Content)
			model.FormatAdminLogs(logs)
			var other model.AuditOther
			require.NoError(t, common.UnmarshalJsonStr(logs[0].Other, &other))
			assert.Equal(t, &model.AuditAdminInfo{AdminID: 9999, AdminUsername: "root-operator", AdminRole: common.RoleRootUser, AuthMethod: "session"}, other.AdminInfo)

			logs, total, err = model.GetUserLogs(user.Id, model.LogFilter{Type: model.LogTypeTopup}, 0, 20)
			require.NoError(t, err)
			assert.EqualValues(t, 1, total)
			require.Len(t, logs, 1)
			other = model.AuditOther{}
			require.NoError(t, common.UnmarshalJsonStr(logs[0].Other, &other))
			assert.Nil(t, other.AdminInfo)
			require.NotNil(t, other.Op)
			assert.Equal(t, tc.action, other.Op.Action)
			params, err := common.Marshal(other.Op.Params)
			require.NoError(t, err)
			expectedParams := model.AuditFields{"target_user_id": user.Id, "target_username": user.Username, "mode": tc.mode, "requested_quota": tc.value, "from": 1000, "to": tc.wantQuota}
			if tc.mode != "override" {
				expectedParams["quota"] = tc.value
			}
			if tc.mode == "add" {
				expectedParams["count_for_lottery"] = tc.countForLottery == nil || *tc.countForLottery
			}
			expected, err := common.Marshal(expectedParams)
			require.NoError(t, err)
			assert.JSONEq(t, string(expected), string(params))
			assert.Equal(t, "quota-test-request", logs[0].RequestId)
			assert.Empty(t, logs[0].Ip, "recipient logs must not disclose the administrator IP")

			logs, total, err = model.GetUserLogs(9999, model.LogFilter{Type: model.LogTypeTopup}, 0, 20)
			require.NoError(t, err)
			assert.Zero(t, total)
			assert.Empty(t, logs)
			var audits []model.AuditLog
			require.NoError(t, model.LOG_DB.Find(&audits).Error)
			require.Len(t, audits, 1)
			assert.Equal(t, 9999, audits[0].UserId)
			assert.Equal(t, "root-operator", audits[0].Username)
			assert.Equal(t, tc.action, audits[0].Action)
			assert.True(t, audits[0].Success)
			params, err = common.Marshal(audits[0].Other.Op.Params)
			require.NoError(t, err)
			assert.JSONEq(t, string(expected), string(params))
			assert.Equal(t, "quota-test-request", audits[0].RequestId)
		})
	}
}

func TestManageUserQuotaFailuresDoNotRecordTopup(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		value      int
		failUpdate bool
	}{
		{"zero_add", "add", 0, false},
		{"negative_subtract", "subtract", -1, false},
		{"invalid_mode", "invalid", 500, false},
		{"add_update_error", "add", 500, true},
		{"subtract_update_error", "subtract", 500, true},
		{"override_update_error", "override", 500, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupManageUserTestDB(t)
			createQuotaTestOperator(t, db, common.RoleRootUser)
			user := model.User{Username: "quota-owner", Role: common.RoleCommonUser, Quota: 1000}
			require.NoError(t, db.Create(&user).Error)
			if tc.failUpdate {
				require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:fail_quota_update", func(tx *gorm.DB) {
					if tx.Statement.Table == "users" {
						tx.AddError(errors.New("quota update unavailable"))
					}
				}))
			}
			recorder := performManageUserRequest(t, fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":%q,"value":%d}`, user.Id, tc.mode, tc.value))
			assert.Contains(t, recorder.Body.String(), `"success":false`)
			require.NoError(t, db.First(&user, user.Id).Error)
			assert.Equal(t, 1000, user.Quota)
			var logCount, auditCount int64
			require.NoError(t, model.LOG_DB.Model(&model.Log{}).Count(&logCount).Error)
			require.NoError(t, model.LOG_DB.Model(&model.AuditLog{}).Count(&auditCount).Error)
			assert.Zero(t, logCount)
			assert.EqualValues(t, 1, auditCount)
			var audit model.AuditLog
			require.NoError(t, model.LOG_DB.First(&audit).Error)
			assert.False(t, audit.Success)
			params, err := common.Marshal(audit.Other.Op.Params)
			require.NoError(t, err)
			assert.NotContains(t, string(params), `"from"`)
			assert.NotContains(t, string(params), `"to"`)
			assert.NotContains(t, string(params), `"target_username"`)
			assert.NotContains(t, string(params), "quota update unavailable")
			reason := "invalid_parameters"
			if tc.failUpdate {
				reason = "database_error"
			}
			assert.Contains(t, string(params), `"failure_reason":"`+reason+`"`)
			assert.Contains(t, string(params), fmt.Sprintf(`"requested_quota":%d`, tc.value))
		})
	}
}

func TestManageUserQuotaLogFailureKeepsSuccessfulAdjustment(t *testing.T) {
	for _, failedTable := range []string{"logs", "audit_logs"} {
		t.Run(failedTable, func(t *testing.T) {
			db := setupManageUserTestDB(t)
			createQuotaTestOperator(t, db, common.RoleRootUser)
			user := model.User{Username: "quota-owner", Role: common.RoleCommonUser, Quota: 1000}
			require.NoError(t, db.Create(&user).Error)
			require.NoError(t, model.LOG_DB.Callback().Create().Before("gorm:create").Register("test:fail_quota_log", func(tx *gorm.DB) {
				if tx.Statement.Table == failedTable {
					tx.AddError(errors.New("quota log unavailable"))
				}
			}))
			recorder := performManageUserRequest(t, fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":"add","value":500}`, user.Id))
			assert.Contains(t, recorder.Body.String(), `"success":true`)
			require.NoError(t, db.First(&user, user.Id).Error)
			assert.Equal(t, 1500, user.Quota)
			var logCount, auditCount int64
			require.NoError(t, model.LOG_DB.Model(&model.Log{}).Count(&logCount).Error)
			require.NoError(t, model.LOG_DB.Model(&model.AuditLog{}).Count(&auditCount).Error)
			if failedTable == "logs" {
				assert.Zero(t, logCount)
				assert.EqualValues(t, 1, auditCount)
			} else {
				assert.EqualValues(t, 1, logCount)
				assert.Zero(t, auditCount)
			}
		})
	}
}

func TestManageUserQuotaTargetsAndWalletBounds(t *testing.T) {
	for _, tc := range []struct {
		name, mode, reason                                string
		before, value, targetID, targetRole, operatorRole int
		deleted, failRead                                 bool
	}{
		{name: "zero_id", mode: "add", value: 1, reason: "invalid_parameters"},
		{name: "negative_id", mode: "subtract", value: 1, targetID: -1, reason: "invalid_parameters"},
		{name: "missing", mode: "override", value: 1, targetID: 12345, reason: "target_not_found"},
		{name: "deleted", mode: "add", value: 1, targetID: 1, deleted: true, reason: "target_not_found"},
		{name: "peer_admin", mode: "add", value: 1, targetID: 1, targetRole: common.RoleAdminUser, operatorRole: common.RoleAdminUser, reason: "permission_denied"},
		{name: "higher_role", mode: "override", value: 1, targetID: 1, targetRole: common.RoleRootUser, operatorRole: common.RoleAdminUser, reason: "permission_denied"},
		{name: "read_error", mode: "add", value: 1, targetID: 1, failRead: true, reason: "database_error"},
		{name: "add_overflow", mode: "add", before: common.MaxWalletQuota, value: 1, targetID: 1, reason: "quota_limit_exceeded"},
		{name: "subtract_underflow", mode: "subtract", before: -common.MaxWalletQuota, value: 1, targetID: 1, reason: "quota_limit_exceeded"},
		{name: "oversized_add", mode: "add", value: common.MaxWalletQuota + 1, targetID: 1, reason: "quota_limit_exceeded"},
		{name: "oversized_subtract", mode: "subtract", value: common.MaxWalletQuota + 1, targetID: 1, reason: "quota_limit_exceeded"},
		{name: "oversized_override", mode: "override", value: -common.MaxWalletQuota - 1, targetID: 1, reason: "quota_limit_exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupManageUserTestDB(t)
			createQuotaTestOperator(t, db, tc.operatorRole)
			user := model.User{Id: 1, Username: "private-target-name", Role: tc.targetRole, Quota: tc.before}
			require.NoError(t, db.Create(&user).Error)
			if tc.deleted {
				require.NoError(t, db.Delete(&user).Error)
			}
			if tc.failRead {
				require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:quota_read_error", func(tx *gorm.DB) {
					if tx.Statement.Table == "users" && len(tx.Statement.Selects) == 0 {
						tx.AddError(errors.New("private database error"))
					}
				}))
			}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/api/user/manage", strings.NewReader(fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":%q,"value":%d}`, tc.targetID, tc.mode, tc.value)))
			role := tc.operatorRole
			if role == 0 {
				role = common.RoleRootUser
			}
			c.Set("id", 9999)
			c.Set("role", role)
			ManageUser(c)
			require.Contains(t, recorder.Body.String(), `"success":false`)
			if tc.failRead {
				require.NoError(t, db.Callback().Query().Remove("test:quota_read_error"))
			}
			require.NoError(t, db.Unscoped().First(&user, user.Id).Error)
			assert.Equal(t, tc.before, user.Quota)
			var audits []model.AuditLog
			require.NoError(t, model.LOG_DB.Find(&audits).Error)
			require.Len(t, audits, 1)
			assert.False(t, audits[0].Success)
			params, err := common.Marshal(audits[0].Other.Op.Params)
			require.NoError(t, err)
			expected, err := common.Marshal(model.AuditFields{"target_user_id": tc.targetID, "mode": tc.mode, "requested_quota": tc.value, "failure_reason": tc.reason})
			require.NoError(t, err)
			assert.JSONEq(t, string(expected), string(params))
			assert.NotContains(t, audits[0].Content, user.Username)
			var count int64
			require.NoError(t, model.LOG_DB.Model(&model.Log{}).Count(&count).Error)
			assert.Zero(t, count)
		})
	}
}

func TestManageUserQuotaMiddlewareKeepsOneOperationPerRequest(t *testing.T) {
	db := setupManageUserTestDB(t)
	pat := "quota-middleware-test-token"
	operator := model.User{Id: 9999, Username: "root-operator", Role: common.RoleRootUser, Status: common.UserStatusEnabled, AuthVersion: 1, AccessToken: &pat, Quota: 1000}
	require.NoError(t, db.Create(&operator).Error)
	router := gin.New()
	router.Use(middleware.RequestId(), middleware.AccessTokenAudit())
	router.POST("/api/user/manage", middleware.AdminAuth(), ManageUser)
	for _, tc := range []struct {
		body, action string
		success      bool
	}{
		{`{"id":9999,"action":"add_quota","mode":"add","value":100}`, "user.quota_add", true},
		{`{"id":9999,"action":"add_quota","mode":"subtract","value":0}`, "user.quota_subtract", false},
		{`{"id":9999,"action":"add_quota","mode":"invalid","value":1}`, "generic", false},
		{`{"id":`, "generic", false},
	} {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/api/user/manage", strings.NewReader(tc.body))
		request.Header.Set("Authorization", "Bearer "+pat)
		request.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(recorder, request)
		assert.Equal(t, http.StatusOK, recorder.Code)
		assert.Contains(t, recorder.Body.String(), fmt.Sprintf(`"success":%t`, tc.success))
		requestID := recorder.Header().Get(common.RequestIdKey)
		require.NotEmpty(t, requestID)
		var audits []model.AuditLog
		require.NoError(t, model.LOG_DB.Where("request_id = ?", requestID).Find(&audits).Error)
		require.Len(t, audits, 2, "one operation audit and one PAT request audit")
		for _, audit := range audits {
			assert.Equal(t, tc.success, audit.Success)
			if audit.Category != model.AuditCategoryOperation {
				continue
			}
			assert.Equal(t, tc.action, audit.Action)
			assert.Equal(t, operator.Id, audit.UserId)
			assert.Equal(t, "/api/user/manage", audit.Route)
			if tc.success {
				params, err := common.Marshal(audit.Other.Op.Params)
				require.NoError(t, err)
				assert.Contains(t, string(params), `"target_user_id":9999`)
				assert.Contains(t, string(params), `"target_username":"root-operator"`)
			}
		}
		var count int64
		require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("request_id = ?", requestID).Count(&count).Error)
		if tc.success {
			assert.EqualValues(t, 1, count)
		} else {
			assert.Zero(t, count)
		}
	}
	require.NoError(t, db.First(&operator, operator.Id).Error)
	assert.Equal(t, 1100, operator.Quota)
}

func TestManageUserQuotaConcurrentSnapshots(t *testing.T) {
	db := setupManageUserTestDB(t)
	user := model.User{Username: "concurrent-quota", Quota: 1000}
	require.NoError(t, db.Create(&user).Error)
	var ready sync.WaitGroup
	ready.Add(2)
	release := make(chan struct{})
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:concurrent_quota_start", func(tx *gorm.DB) {
		if tx.Statement.Table == "users" {
			ready.Done()
			<-release
		}
	}))
	type result struct {
		adjustment *model.UserQuotaAdjustment
		err        error
		value      int
	}
	results := make(chan result, 2)
	for _, value := range []int{10, 20} {
		go func(value int) {
			adjustment, err := model.AdjustUserQuota(user.Id, 9999, common.RoleRootUser, "add", value, true)
			results <- result{adjustment, err, value}
		}(value)
	}
	ready.Wait()
	close(release)
	var committed []model.UserQuotaAdjustment
	for range 2 {
		result := <-results
		if result.err != nil {
			require.True(t, common.UsingMainDatabase(common.DatabaseTypeSQLite), "row-locking databases must serialize both adjustments: %v", result.err)
			assert.Contains(t, strings.ToLower(result.err.Error()), "locked")
			assert.Nil(t, result.adjustment)
			continue
		}
		require.NotNil(t, result.adjustment)
		assert.Equal(t, result.value, result.adjustment.After-result.adjustment.Before)
		committed = append(committed, *result.adjustment)
	}
	require.NoError(t, db.Callback().Query().Remove("test:concurrent_quota_start"))
	require.NotEmpty(t, committed)
	sort.Slice(committed, func(i, j int) bool { return committed[i].Before < committed[j].Before })
	balance := 1000
	for _, adjustment := range committed {
		assert.Equal(t, balance, adjustment.Before)
		balance = adjustment.After
	}
	require.NoError(t, db.First(&user, user.Id).Error)
	assert.Equal(t, balance, user.Quota)
}

func TestManageUserQuotaCacheUsesCommittedIntegerDifference(t *testing.T) {
	for _, tc := range []struct {
		name, mode                               string
		before, cached, value, after, wantCached int
		failUpdate, failCache, missingCache      bool
	}{
		{name: "add_preserves_reservations", mode: "add", before: 1000, cached: 900, value: 500, after: 1500, wantCached: 1400},
		{name: "subtract_preserves_reservations", mode: "subtract", before: 1000, cached: 900, value: 500, after: 500, wantCached: 400},
		{name: "override_preserves_reservations", mode: "override", before: 1000, cached: 900, value: 2000, after: 2000, wantCached: 1900},
		{name: "large_odd_difference", mode: "override", before: common.MaxWalletQuota - 1, cached: common.MaxWalletQuota - 1, value: -common.MaxWalletQuota, after: -common.MaxWalletQuota, wantCached: -common.MaxWalletQuota},
		{name: "rollback_does_not_change_cache", mode: "subtract", before: 1000, cached: 900, value: 500, after: 1000, wantCached: 900, failUpdate: true},
		{name: "cache_error_keeps_committed_change", mode: "add", before: 1000, value: 500, after: 1500, failCache: true},
		{name: "missing_cache_is_not_partially_created", mode: "add", before: 1000, value: 500, after: 1500, missingCache: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupManageUserTestDB(t)
			operator := createQuotaTestOperator(t, db, common.RoleRootUser)
			server := miniredis.RunT(t)
			oldRDB := common.RDB
			common.RDB = redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
			common.RedisEnabled = true
			t.Cleanup(func() { _ = common.RDB.Close(); common.RDB = oldRDB })
			user := model.User{Username: "cached-quota", Quota: tc.before, AuthVersion: 1}
			require.NoError(t, db.Create(&user).Error)
			cache, err := model.GetUserCache(user.Id)
			require.NoError(t, err)
			assert.Equal(t, tc.before, cache.Quota)
			_, err = model.GetUserCache(operator.Id)
			require.NoError(t, err)
			keys := server.Keys()
			var quotaKey string
			for _, key := range keys {
				if server.HGet(key, "Id") == strconv.Itoa(user.Id) && server.HGet(key, "Quota") != "" {
					quotaKey = key
					break
				}
			}
			require.NotEmpty(t, quotaKey)
			server.HSet(quotaKey, "Quota", strconv.Itoa(tc.cached))
			if tc.missingCache {
				server.Del(quotaKey)
			}
			if tc.failCache {
				server.SetError("ERR quota cache unavailable")
			}
			if tc.failUpdate {
				require.NoError(t, db.Callback().Update().After("gorm:update").Register("test:cache_quota_rollback", func(tx *gorm.DB) {
					if tx.Statement.Table == "users" {
						tx.AddError(errors.New("quota rollback"))
					}
				}))
			}
			recorder := performManageUserRequest(t, fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":%q,"value":%d}`, user.Id, tc.mode, tc.value))
			assert.Contains(t, recorder.Body.String(), fmt.Sprintf(`"success":%t`, !tc.failUpdate))
			require.NoError(t, db.First(&user, user.Id).Error)
			assert.Equal(t, tc.after, user.Quota)
			if tc.missingCache {
				// Log username lookup may hydrate the whole user after commit.
				if server.Exists(quotaKey) {
					assert.Equal(t, strconv.Itoa(user.Id), server.HGet(quotaKey, "Id"))
					assert.NotEmpty(t, server.HGet(quotaKey, "CacheSchema"))
					assert.Equal(t, strconv.Itoa(tc.after), server.HGet(quotaKey, "Quota"))
				}
			} else if !tc.failCache {
				assert.Equal(t, strconv.Itoa(tc.wantCached), server.HGet(quotaKey, "Quota"))
			}
		})
	}
}

// Saving notification settings starts from what the user stored: fields the
// form does not manage stay, and switches an older client leaves out keep
// their stored values. Only administrators change the channel and upstream
// switches, and a threshold of 0 means the site default.
func TestUpdateUserSettingKeepsWhatTheRequestLeavesOut(t *testing.T) {
	on, off := true, false
	stored := dto.UserSetting{
		NotifyType:                       dto.NotifyTypeBark,
		BarkUrl:                          "https://api.day.app/key/{{title}}/{{content}}",
		QuotaWarningThreshold:            500000,
		QuotaWarningEnabled:              &off,
		ChannelNotifyEnabled:             &on,
		UpstreamModelUpdateNotifyEnabled: true,
		Language:                         "zhCN",
		SidebarModules:                   `{"chat":{"enabled":true}}`,
		BillingPreference:                "wallet_only",
	}
	kept := func(setting dto.UserSetting) dto.UserSetting {
		setting.Language, setting.SidebarModules, setting.BillingPreference = stored.Language, stored.SidebarModules, stored.BillingPreference
		return setting
	}
	switchesChanged := `{"notify_type":"email","quota_warning_threshold":0,"quota_warning_enabled":true,"channel_notify_enabled":false,"upstream_model_update_notify_enabled":false}`
	for _, tc := range []struct {
		name        string
		role        int
		body        string
		wantSuccess bool
		want        dto.UserSetting
	}{
		{
			name:        "older client without the new switches",
			role:        common.RoleAdminUser,
			body:        `{"notify_type":"webhook","quota_warning_threshold":2000,"webhook_url":"https://example.com/hook","webhook_secret":"hook-secret","accept_unset_model_ratio_model":true,"record_ip_log":true}`,
			wantSuccess: true,
			want: kept(dto.UserSetting{
				NotifyType: dto.NotifyTypeWebhook, WebhookUrl: "https://example.com/hook", WebhookSecret: "hook-secret",
				QuotaWarningThreshold: 2000, QuotaWarningEnabled: &off, ChannelNotifyEnabled: &on, UpstreamModelUpdateNotifyEnabled: true,
				AcceptUnsetRatioModel: true, RecordIpLog: true,
			}),
		},
		{
			name:        "administrator changes the switches and uses the site default threshold",
			role:        common.RoleAdminUser,
			body:        switchesChanged,
			wantSuccess: true,
			want:        kept(dto.UserSetting{NotifyType: dto.NotifyTypeEmail, QuotaWarningEnabled: &on, ChannelNotifyEnabled: &off}),
		},
		{
			name:        "user cannot change the administrator switches",
			role:        common.RoleCommonUser,
			body:        switchesChanged,
			wantSuccess: true,
			want:        kept(dto.UserSetting{NotifyType: dto.NotifyTypeEmail, QuotaWarningEnabled: &on, ChannelNotifyEnabled: &on, UpstreamModelUpdateNotifyEnabled: true}),
		},
		{
			name: "negative threshold",
			role: common.RoleCommonUser,
			body: `{"notify_type":"email","quota_warning_threshold":-1}`,
			want: stored,
		},
		{
			name:        "ordinary user opts in to request redaction",
			role:        common.RoleCommonUser,
			body:        `{"notify_type":"email","request_redaction_enabled":true}`,
			wantSuccess: true,
			want: kept(dto.UserSetting{
				NotifyType: dto.NotifyTypeEmail, RequestRedactionEnabled: true,
				QuotaWarningEnabled: &off, ChannelNotifyEnabled: &on, UpstreamModelUpdateNotifyEnabled: true,
			}),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupManageUserTestDB(t)
			setting, err := common.Marshal(stored)
			require.NoError(t, err)
			user := model.User{Username: "setting-owner", Role: tc.role, Status: common.UserStatusEnabled, AffCode: "setting-owner-aff", Setting: string(setting)}
			require.NoError(t, db.Create(&user).Error)

			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPut, "/api/user/setting", strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set("id", user.Id)
			UpdateUserSetting(c)

			assert.Contains(t, recorder.Body.String(), fmt.Sprintf(`"success":%t`, tc.wantSuccess))
			require.NoError(t, db.First(&user, user.Id).Error)
			assert.Equal(t, tc.want, user.GetSetting())
			if tc.want.RequestRedactionEnabled {
				// An older client may save unrelated settings without resetting
				// consent. An explicit false revokes it, including cached relay settings.
				for _, body := range []string{`{"notify_type":"email"}`, `{"notify_type":"email","request_redaction_enabled":false}`} {
					c.Request = httptest.NewRequest(http.MethodPut, "/api/user/setting", strings.NewReader(body))
					c.Request.Header.Set("Content-Type", "application/json")
					UpdateUserSetting(c)
					require.NoError(t, db.First(&user, user.Id).Error)
					expected := !strings.Contains(body, `"request_redaction_enabled":false`)
					assert.Equal(t, expected, user.GetSetting().RequestRedactionEnabled)
					cached, err := model.GetUserCache(user.Id)
					require.NoError(t, err)
					assert.Equal(t, expected, cached.GetSetting().RequestRedactionEnabled)
				}
			}
		})
	}
}

func TestAdminGrantLotteryAttemptsToAllAuthorizationAndValidation(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.LotteryActivity{}, &model.LotteryAttemptGrant{}))
	previousMaster, previousSecure := common.IsMasterNode, common.SessionCookieSecure
	common.IsMasterNode, common.SessionCookieSecure = true, true
	t.Cleanup(func() { common.IsMasterNode, common.SessionCookieSecure = previousMaster, previousSecure })
	require.NoError(t, authz.Init(db))
	require.NoError(t, db.Create(&model.LotteryActivity{Name: model.PaymentLotteryName}).Error)
	root := createQuotaTestOperator(t, db, common.RoleRootUser)
	admin := model.User{Username: "bulk-admin", Role: common.RoleAdminUser, Status: common.UserStatusEnabled, AuthVersion: 1, AffCode: "bulk-admin"}
	user := model.User{Username: "bulk-user", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, AuthVersion: 1, AffCode: "bulk-user"}
	require.NoError(t, db.Create(&admin).Error)
	require.NoError(t, db.Create(&user).Error)
	require.NoError(t, authz.SetUserPermissions(admin.Id, authz.PermissionsMap{authz.ResourceLottery: {authz.ActionOperate: true}}))
	tokens := map[int]string{}
	for _, account := range []model.User{root, admin, user} {
		require.NoError(t, model.PublishUserAuthCache(account.Id))
		bundle, err := service.CreateLoginSession(account.Id, "password", "127.0.0.1", "bulk-grant-test")
		require.NoError(t, err)
		tokens[account.Id] = bundle.AccessToken
	}
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.POST("/api/lottery/admin/users/attempts", middleware.AdminAuth(), middleware.RequirePermission(authz.LotteryOperate), middleware.SessionCookieOriginGuard(), AdminGrantLotteryAttemptsToAll)
	for _, tc := range []struct {
		name, body, origin string
		operatorID, status int
		success            bool
	}{
		{"anonymous", `{"count":1,"request_id":"denied"}`, "https://panel.example.com", 0, http.StatusUnauthorized, false},
		{"common user", `{"count":1,"request_id":"denied"}`, "https://panel.example.com", user.Id, http.StatusForbidden, false},
		{"admin with lottery permission", `{"count":1,"request_id":"denied"}`, "https://panel.example.com", admin.Id, http.StatusForbidden, false},
		{"foreign origin", `{"count":1,"request_id":"denied"}`, "https://foreign.example.com", root.Id, http.StatusForbidden, false},
		{"missing origin", `{"count":1,"request_id":"denied"}`, "", root.Id, http.StatusForbidden, false},
		{"zero", `{"count":0,"request_id":"invalid"}`, "https://panel.example.com", root.Id, http.StatusBadRequest, false},
		{"over maximum", `{"count":1000001,"request_id":"invalid"}`, "https://panel.example.com", root.Id, http.StatusBadRequest, false},
		{"fraction", `{"count":1.5,"request_id":"invalid"}`, "https://panel.example.com", root.Id, http.StatusOK, false},
		{"missing request ID", `{"count":1}`, "https://panel.example.com", root.Id, http.StatusBadRequest, false},
		{"long reason", fmt.Sprintf(`{"count":1,"request_id":"invalid","reason":%q}`, strings.Repeat("x", 256)), "https://panel.example.com", root.Id, http.StatusBadRequest, false},
		{"root grant", `{"count":2,"request_id":"bulk-http","reason":"Gift"}`, "https://panel.example.com", root.Id, http.StatusOK, true},
		{"identical retry", `{"count":2,"request_id":"bulk-http","reason":"Gift"}`, "https://panel.example.com", root.Id, http.StatusOK, true},
		{"changed retry", `{"count":3,"request_id":"bulk-http","reason":"Gift"}`, "https://panel.example.com", root.Id, http.StatusConflict, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "https://panel.example.com/api/lottery/admin/users/attempts", strings.NewReader(tc.body))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Origin", tc.origin)
			if token := tokens[tc.operatorID]; token != "" {
				request.Header.Set("Authorization", "Bearer "+token)
			}
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, request)
			assert.Equal(t, tc.status, response.Code, response.Body.String())
			var body struct {
				Success bool `json:"success"`
				Data    struct {
					UsersCount int `json:"users_count"`
					Count      int `json:"count"`
				} `json:"data"`
			}
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &body))
			assert.Equal(t, tc.success, body.Success)
			if tc.success {
				assert.Equal(t, 3, body.Data.UsersCount)
				assert.Equal(t, 2, body.Data.Count)
			}
		})
	}
	var grants []model.LotteryAttemptGrant
	require.NoError(t, db.Order("user_id").Find(&grants).Error)
	require.Len(t, grants, 3)
	for _, grant := range grants {
		assert.Equal(t, 2, grant.Remaining)
		assert.Equal(t, root.Id, grant.OperatorId)
	}
}

func TestAdminGrantLotteryAttemptsToAllRetainsRecipientSnapshot(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.LotteryActivity{}, &model.LotteryAttemptGrant{}, &model.TopUp{}, &model.SubscriptionOrder{}))
	root := createQuotaTestOperator(t, db, common.RoleRootUser)
	users := []model.User{
		{Username: "all-normal", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, AffCode: "all-normal"},
		{Username: "all-admin", Role: common.RoleAdminUser, Status: common.UserStatusEnabled, AffCode: "all-admin"},
		{Username: "all-disabled", Role: common.RoleCommonUser, Status: common.UserStatusDisabled, AffCode: "all-disabled"},
		{Username: "all-deleted", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, AffCode: "all-deleted"},
	}
	require.NoError(t, db.Create(&users).Error)
	require.NoError(t, db.Delete(&users[3]).Error)
	_, err := model.GrantLotteryAttemptsToAll(root.Id, root.Role, 2, "all-snapshot", " Gift ")
	require.ErrorIs(t, err, model.ErrLotteryPoolMissing)
	require.NoError(t, db.Create(&model.LotteryActivity{Name: model.PaymentLotteryName}).Error)
	count, err := model.GrantLotteryAttemptsToAll(root.Id, root.Role, 2, "all-snapshot", " Gift ")
	require.NoError(t, err)
	assert.Equal(t, 4, count)
	var grants []model.LotteryAttemptGrant
	require.NoError(t, db.Order("user_id").Find(&grants).Error)
	require.Len(t, grants, 4)
	ids := make([]int, 0, len(grants))
	for _, grant := range grants {
		ids = append(ids, grant.UserId)
		assert.Equal(t, 2, grant.Count)
		assert.Equal(t, 2, grant.Remaining)
		assert.Equal(t, root.Id, grant.OperatorId)
		assert.Equal(t, "Gift", grant.Reason)
		assert.Positive(t, grant.CreatedAt)
	}
	assert.ElementsMatch(t, []int{root.Id, users[0].Id, users[1].Id, users[2].Id}, ids)
	require.NoError(t, db.Model(&grants[0]).Update("remaining", 0).Error)
	history, err := model.GetLotteryAttemptHistoryPage(grants[0].UserId, 1, 20, time.Now())
	require.NoError(t, err)
	require.Len(t, history.Items, 1)
	assert.Equal(t, "admin_grant", history.Items[0].Source)
	assert.Equal(t, 2, history.Items[0].Count)
	assert.Equal(t, "Gift", history.Items[0].Reason)
	require.NoError(t, db.Delete(&users[1]).Error)
	newcomer := model.User{Username: "all-newcomer", AffCode: "all-newcomer"}
	require.NoError(t, db.Create(&newcomer).Error)
	count, err = model.GrantLotteryAttemptsToAll(root.Id, root.Role, 2, "all-snapshot", "Gift")
	require.NoError(t, err)
	assert.Equal(t, 4, count)
	var remaining int
	require.NoError(t, db.Model(&model.LotteryAttemptGrant{}).Where("id = ?", grants[0].Id).Pluck("remaining", &remaining).Error)
	assert.Zero(t, remaining)
	var newcomerGrants int64
	require.NoError(t, db.Model(&model.LotteryAttemptGrant{}).Where("user_id = ?", newcomer.Id).Count(&newcomerGrants).Error)
	assert.Zero(t, newcomerGrants)
	for _, tc := range []struct {
		operatorID, count int
		reason            string
	}{
		{root.Id, 3, "Gift"}, {root.Id, 2, "Changed"}, {users[0].Id, 2, "Gift"},
	} {
		_, err := model.GrantLotteryAttemptsToAll(tc.operatorID, root.Role, tc.count, "all-snapshot", tc.reason)
		require.ErrorIs(t, err, model.ErrLotteryIdempotencyConflict)
	}
	_, err = model.GrantLotteryAttempts(users[0].Id, root.Id, root.Role, 2, grants[0].RequestId, "Gift")
	require.ErrorIs(t, err, model.ErrLotteryInvalidConfig, "single grants cannot forge a bulk request")
	count, err = model.GrantLotteryAttemptsToAll(root.Id, root.Role, 1, "all-new-batch", "New gift")
	require.NoError(t, err)
	assert.Equal(t, 4, count)
	require.NoError(t, db.Model(&model.LotteryAttemptGrant{}).Where("user_id = ?", newcomer.Id).Count(&newcomerGrants).Error)
	assert.EqualValues(t, 1, newcomerGrants)
}

func TestAdminGrantLotteryAttemptsToAllRollsBackEarlierBatches(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.LotteryActivity{}, &model.LotteryAttemptGrant{}))
	require.NoError(t, db.Create(&model.LotteryActivity{Name: model.PaymentLotteryName}).Error)
	root := createQuotaTestOperator(t, db, common.RoleRootUser)
	// Put the capped recipient after a full insert batch, so rollback must undo earlier writes.
	for id := 1; id <= 101; id++ {
		require.NoError(t, db.Create(&model.User{Id: id, Username: fmt.Sprintf("bulk-member-%d", id), AffCode: fmt.Sprintf("bulk-member-%d", id)}).Error)
	}
	seed := model.LotteryAttemptGrant{UserId: root.Id, OperatorId: root.Id, Count: model.LotteryMaxGrantedAttempts, Remaining: model.LotteryMaxGrantedAttempts, RequestId: "capped-root"}
	require.NoError(t, db.Create(&seed).Error)
	count, err := model.GrantLotteryAttemptsToAll(root.Id, root.Role, 1, "atomic-batch", "Gift")
	require.ErrorIs(t, err, model.ErrLotteryGrantLimit)
	assert.Zero(t, count)
	var stored int64
	require.NoError(t, db.Model(&model.LotteryAttemptGrant{}).Count(&stored).Error)
	assert.EqualValues(t, 1, stored)
	require.NoError(t, db.Model(&seed).Update("remaining", 0).Error)
	count, err = model.GrantLotteryAttemptsToAll(root.Id, root.Role, 1, "atomic-batch", "Gift")
	require.NoError(t, err)
	assert.Equal(t, 102, count)
	require.NoError(t, db.Model(&model.LotteryAttemptGrant{}).Count(&stored).Error)
	assert.EqualValues(t, 103, stored)
}

func TestAdminGrantLotteryAttemptsToAllConcurrentRetries(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.LotteryActivity{}, &model.LotteryAttemptGrant{}))
	require.NoError(t, db.Create(&model.LotteryActivity{Name: model.PaymentLotteryName}).Error)
	root := createQuotaTestOperator(t, db, common.RoleRootUser)
	require.NoError(t, db.Create(&model.User{Username: "concurrent-bulk-user", AffCode: "concurrent-bulk-user"}).Error)
	start := make(chan struct{})
	var wg sync.WaitGroup
	var counts [2]int
	var errs [2]error
	for i := range 2 {
		wg.Go(func() {
			<-start
			counts[i], errs[i] = model.GrantLotteryAttemptsToAll(root.Id, root.Role, 1, "concurrent-bulk", "Gift")
		})
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil && common.UsingMainDatabase(common.DatabaseTypeSQLite) {
			// SQLite can reject a concurrent writer; retry the complete request after it finishes.
			require.ErrorContains(t, err, "SQLITE_BUSY")
			counts[i], err = model.GrantLotteryAttemptsToAll(root.Id, root.Role, 1, "concurrent-bulk", "Gift")
		}
		require.NoError(t, err)
		assert.Equal(t, 2, counts[i])
	}
	var grants []model.LotteryAttemptGrant
	require.NoError(t, db.Find(&grants).Error)
	require.Len(t, grants, 2)
	for _, grant := range grants {
		assert.Equal(t, 1, grant.Remaining)
	}
}
