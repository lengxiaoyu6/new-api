package model

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const PaymentLotteryName = "online-payment-lottery"

const LotteryMaxGrantedAttempts = 1_000_000

const lotteryBulkGrantPrefix = "lottery-bulk-"
const lotteryPaymentStepCents = 1500

var (
	ErrLotteryGrantInvalid        = errors.New("Draw attempts must be an integer between 1 and 1000000")
	ErrLotteryGrantLimit          = errors.New("The user has too many unused granted draw attempts")
	ErrLotteryGrantPermission     = errors.New("No permission to update users of same or higher permission level")
	ErrLotteryBulkGrantPermission = errors.New("Only root administrators can grant draw attempts to all users")
	ErrLotteryPoolMissing         = errors.New("No lottery prize pool configured")
)

// LotteryAttemptGrant retains the operator and original count after consumption.
type LotteryAttemptGrant struct {
	Id         int    `json:"id" gorm:"primaryKey"`
	UserId     int    `json:"user_id" gorm:"not null;index"`
	Count      int    `json:"count" gorm:"not null"`
	Remaining  int    `json:"remaining" gorm:"not null"`
	RequestId  string `json:"request_id" gorm:"type:varchar(128);not null;uniqueIndex"`
	OperatorId int    `json:"operator_id" gorm:"not null;index"`
	Reason     string `json:"reason" gorm:"type:varchar(255);not null"`
	CreatedAt  int64  `json:"created_at" gorm:"bigint;not null"`
}

func GrantLotteryAttempts(userID, operatorID, operatorRole, count int, requestID, reason string) (*LotteryAttemptGrant, error) {
	requestID, reason = strings.TrimSpace(requestID), strings.TrimSpace(reason)
	if userID <= 0 || operatorID <= 0 || count <= 0 || count > LotteryMaxGrantedAttempts {
		return nil, ErrLotteryGrantInvalid
	}
	if len(requestID) == 0 || len(requestID) > 128 || strings.HasPrefix(requestID, lotteryBulkGrantPrefix) || utf8.RuneCountInString(reason) > 255 {
		return nil, ErrLotteryInvalidConfig
	}
	if operatorRole < common.RoleAdminUser {
		return nil, ErrLotteryGrantPermission
	}
	var grant LotteryAttemptGrant
	err := DB.Transaction(func(tx *gorm.DB) error {
		// Draws take the same user lock, serializing grants and consumption.
		var user User
		if err := lockForUpdate(tx).Select("id, role").First(&user, userID).Error; err != nil {
			return err
		}
		if operatorRole != common.RoleRootUser && operatorRole <= user.Role {
			return ErrLotteryGrantPermission
		}
		err := tx.Where("request_id = ?", requestID).First(&grant).Error
		if err == nil {
			if grant.UserId != userID || grant.OperatorId != operatorID || grant.Count != count || grant.Reason != reason {
				return ErrLotteryIdempotencyConflict
			}
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		var activity LotteryActivity
		if err := tx.Select("id").Where("name = ?", PaymentLotteryName).First(&activity).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrLotteryPoolMissing
			}
			return err
		}
		var remaining int64
		if err := tx.Model(&LotteryAttemptGrant{}).Where("user_id = ?", userID).
			Select("COALESCE(SUM(remaining), 0)").Scan(&remaining).Error; err != nil {
			return err
		}
		if remaining > int64(LotteryMaxGrantedAttempts-count) {
			return ErrLotteryGrantLimit
		}
		grant = LotteryAttemptGrant{
			UserId: userID, Count: count, Remaining: count, RequestId: requestID,
			OperatorId: operatorID, Reason: reason, CreatedAt: common.GetTimestamp(),
		}
		return tx.Create(&grant).Error
	})
	if err != nil {
		return nil, err
	}
	return &grant, nil
}

// GrantLotteryAttemptsToAll commits the recipient snapshot and all grants together.
// The namespaced request IDs retain the original result even after users join or leave.
func GrantLotteryAttemptsToAll(operatorID, operatorRole, count int, requestID, reason string) (int, error) {
	if operatorRole != common.RoleRootUser {
		return 0, ErrLotteryBulkGrantPermission
	}
	requestID, reason = strings.TrimSpace(requestID), strings.TrimSpace(reason)
	if operatorID <= 0 || count <= 0 || count > LotteryMaxGrantedAttempts {
		return 0, ErrLotteryGrantInvalid
	}
	if len(requestID) == 0 || len(requestID) > 128 || utf8.RuneCountInString(reason) > 255 {
		return 0, ErrLotteryInvalidConfig
	}
	prefix := fmt.Sprintf("%s%x-", lotteryBulkGrantPrefix, sha256.Sum256([]byte(requestID)))
	var recipients int
	err := DB.Transaction(func(tx *gorm.DB) error {
		// Lock users in ID order before reading grants, matching single grants and draws.
		var users []User
		if err := lockForUpdate(tx).Select("id").Order("id ASC").Find(&users).Error; err != nil {
			return err
		}
		var previous []LotteryAttemptGrant
		if err := lockForUpdate(tx).Where("request_id LIKE ?", prefix+"%").Find(&previous).Error; err != nil {
			return err
		}
		if len(previous) > 0 {
			for _, grant := range previous {
				if grant.OperatorId != operatorID || grant.Count != count || grant.Reason != reason {
					return ErrLotteryIdempotencyConflict
				}
			}
			recipients = len(previous)
			return nil
		}
		if len(users) == 0 {
			return gorm.ErrRecordNotFound
		}
		var activity LotteryActivity
		if err := tx.Select("id").Where("name = ?", PaymentLotteryName).First(&activity).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrLotteryPoolMissing
			}
			return err
		}
		now := common.GetTimestamp()
		// Bound SQL parameters for SQLite as well as MySQL and PostgreSQL.
		const batchSize = 100
		for start := 0; start < len(users); start += batchSize {
			batch := users[start:min(start+batchSize, len(users))]
			ids := make([]int, 0, len(batch))
			for _, user := range batch {
				ids = append(ids, user.Id)
			}
			var overLimit []int
			if err := tx.Model(&LotteryAttemptGrant{}).Select("user_id").Where("user_id IN ?", ids).
				Group("user_id").Having("SUM(remaining) > ?", LotteryMaxGrantedAttempts-count).
				Limit(1).Pluck("user_id", &overLimit).Error; err != nil {
				return err
			}
			if len(overLimit) > 0 {
				return ErrLotteryGrantLimit
			}
			grants := make([]LotteryAttemptGrant, 0, len(batch))
			for _, user := range batch {
				grants = append(grants, LotteryAttemptGrant{
					UserId: user.Id, Count: count, Remaining: count,
					RequestId:  fmt.Sprintf("%s%d", prefix, user.Id),
					OperatorId: operatorID, Reason: reason, CreatedAt: now,
				})
			}
			if err := tx.Create(&grants).Error; err != nil {
				return err
			}
		}
		recipients = len(users)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return recipients, nil
}

const (
	LotteryAttemptSourcePayment      = "payment"
	LotteryAttemptSourceAdminBalance = "admin_balance"
	LotteryAttemptSourceAdminGrant   = "admin_grant"
)

// LotteryBalanceCredit records an administrator balance addition that counts
// toward the cumulative payment lottery progress.
type LotteryBalanceCredit struct {
	Id          int   `json:"id" gorm:"primaryKey"`
	UserId      int   `json:"user_id" gorm:"not null;index"`
	Quota       int64 `json:"quota" gorm:"not null"`
	AmountCents int64 `json:"amount_cents" gorm:"not null"`
	OperatorId  int   `json:"operator_id" gorm:"not null;index"`
	CreatedAt   int64 `json:"created_at" gorm:"bigint;not null;index"`
}

func calculateAdminQuotaLotteryCents(quota int, group string) int64 {
	if quota <= 0 || common.QuotaPerUnit <= 0 || math.IsNaN(common.QuotaPerUnit) || math.IsInf(common.QuotaPerUnit, 0) {
		return 0
	}
	price := operation_setting.Price
	if price <= 0 || math.IsNaN(price) || math.IsInf(price, 0) {
		return 0
	}
	group = strings.TrimSpace(group)
	if group == "" {
		group = "default"
	}
	ratio := common.GetTopupGroupRatio(group)
	if ratio <= 0 || math.IsNaN(ratio) || math.IsInf(ratio, 0) {
		ratio = 1
	}
	cents := decimal.NewFromInt(int64(quota)).
		Mul(decimal.NewFromFloat(price)).
		Mul(decimal.NewFromFloat(ratio)).
		Mul(decimal.NewFromInt(100)).
		Div(decimal.NewFromFloat(common.QuotaPerUnit)).
		Round(0)
	if cents.LessThanOrEqual(decimal.Zero) || cents.GreaterThan(decimal.NewFromInt(math.MaxInt64)) {
		return 0
	}
	return cents.IntPart()
}

// LotteryPaymentUsage records draws earned under the former per-order rule.
type LotteryPaymentUsage struct {
	TopUpId   int   `json:"top_up_id" gorm:"primaryKey;autoIncrement:false"`
	UserId    int   `json:"user_id" gorm:"not null;index"`
	DrawId    int   `json:"draw_id" gorm:"not null;uniqueIndex"`
	CreatedAt int64 `json:"created_at" gorm:"bigint;not null"`
}

func lotteryOnlinePayments(tx *gorm.DB, userID int, providers ...string) *gorm.DB {
	if len(providers) == 0 {
		providers = []string{PaymentProviderEpay, PaymentProviderStripe, PaymentProviderCreem, PaymentProviderWaffo, PaymentProviderWaffoPancake, PaymentProviderPerPay}
	}
	subscriptions := tx.Model(&SubscriptionOrder{}).Select("trade_no").
		Where("user_id = ? AND status = ? AND money > 0 AND payment_provider IN ? AND payment_method <> ?",
			userID, common.TopUpStatusSuccess, providers, PaymentMethodBalance)
	return tx.Model(&TopUp{}).
		Where("user_id = ? AND status = ? AND money > 0", userID, common.TopUpStatusSuccess).
		Where("payment_method <> ? AND (payment_provider IN ? OR trade_no IN (?))", PaymentMethodBalance, providers, subscriptions)
}

func usedLotteryPayments(tx *gorm.DB, userID int) *gorm.DB {
	return tx.Model(&LotteryPaymentUsage{}).Select("top_up_id").Where("user_id = ?", userID)
}

func legacyLotteryPayments(tx *gorm.DB, userID int, activity LotteryActivity, acceptedAt int64) *gorm.DB {
	if activity.PaymentAmountStartAt > 0 {
		acceptedAt = min(acceptedAt, activity.PaymentAmountStartAt-1)
	}
	return lotteryOnlinePayments(tx, userID).
		Where("complete_time >= ? AND complete_time <= ?", activity.StartAt, acceptedAt)
}

func cumulativeLotteryPaymentCents(tx *gorm.DB, userID int, activity LotteryActivity, acceptedAt int64, record func(LotteryAttemptHistoryItem)) (int64, error) {
	if activity.PaymentAmountStartAt == 0 || activity.PaymentAmountStartAt > acceptedAt {
		return 0, nil
	}
	startAt := max(activity.StartAt, activity.PaymentAmountStartAt)
	confirmed := tx.Model(&PerPayOrder{}).Select("trade_no AS confirmed_trade_no, received_amount_cents").
		Where("payment_status = ? AND refund_status = ? AND received_amount_cents > 0", "CONFIRMED", "NONE")
	rows, err := lotteryOnlinePayments(tx, userID, PaymentProviderEpay, PaymentProviderPerPay).
		Joins("LEFT JOIN (?) AS perpay ON perpay.confirmed_trade_no = top_ups.trade_no AND payment_provider = ?", confirmed, PaymentProviderPerPay).
		Where("payment_provider IS NULL OR payment_provider <> ? OR perpay.confirmed_trade_no IS NOT NULL", PaymentProviderPerPay).
		Where("complete_time >= ? AND complete_time <= ?", startAt, acceptedAt).
		Where("id NOT IN (?)", usedLotteryPayments(tx, userID)).
		Select("id, complete_time, money, COALESCE(perpay.received_amount_cents, 0)").
		Order("complete_time ASC, id ASC").Rows()
	if err != nil {
		return 0, err
	}

	type cumulativeEvent struct {
		item      LotteryAttemptHistoryItem
		paidCents int64
	}
	var events []cumulativeEvent
	for rows.Next() {
		item := LotteryAttemptHistoryItem{Source: LotteryAttemptSourcePayment}
		var money float64
		var paidCents int64
		if err := rows.Scan(&item.Id, &item.CreatedAt, &money, &paidCents); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if paidCents == 0 {
			amount, err := decimal.NewFromString(strconv.FormatFloat(money, 'f', 2, 64))
			if err != nil {
				_ = rows.Close()
				return 0, ErrLotteryQualification
			}
			cents := amount.Shift(2)
			if cents.GreaterThan(decimal.NewFromInt(math.MaxInt64)) {
				_ = rows.Close()
				return 0, ErrLotteryQualification
			}
			paidCents = cents.IntPart()
		}
		if paidCents <= 0 {
			continue
		}
		events = append(events, cumulativeEvent{item: item, paidCents: paidCents})
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return 0, rowsErr
	}

	var credits []LotteryBalanceCredit
	if err := tx.Where("user_id = ? AND amount_cents > 0 AND created_at >= ? AND created_at <= ?", userID, startAt, acceptedAt).
		Order("created_at ASC, id ASC").Find(&credits).Error; err != nil {
		return 0, err
	}
	for _, credit := range credits {
		events = append(events, cumulativeEvent{
			item:      LotteryAttemptHistoryItem{Id: credit.Id, Source: LotteryAttemptSourceAdminBalance, CreatedAt: credit.CreatedAt},
			paidCents: credit.AmountCents,
		})
	}
	slices.SortFunc(events, func(left, right cumulativeEvent) int {
		if order := cmp.Compare(left.item.CreatedAt, right.item.CreatedAt); order != 0 {
			return order
		}
		if order := cmp.Compare(left.item.Source, right.item.Source); order != 0 {
			return order
		}
		return cmp.Compare(left.item.Id, right.item.Id)
	})

	var totalCents int64
	for _, event := range events {
		if event.paidCents > math.MaxInt64-totalCents {
			return 0, ErrLotteryQualification
		}
		before := totalCents / lotteryPaymentStepCents
		totalCents += event.paidCents
		if earned := totalCents/lotteryPaymentStepCents - before; record != nil && earned > 0 {
			event.item.Count = int(earned)
			record(event.item)
		}
	}
	return totalCents, nil
}

func cumulativeLotteryPaymentStatus(tx *gorm.DB, userID int, activity LotteryActivity, acceptedAt int64) (*LotteryPaymentProgress, int64, error) {
	if activity.PaymentAmountStartAt == 0 || activity.PaymentAmountStartAt > acceptedAt {
		return nil, 0, nil
	}
	totalCents, err := cumulativeLotteryPaymentCents(tx, userID, activity, acceptedAt, nil)
	if err != nil {
		return nil, 0, err
	}
	var usedAttempts int64
	if err := tx.Model(&LotteryDraw{}).
		Where("activity_id = ? AND user_id = ? AND cumulative_paid = ?", activity.Id, userID, true).
		Count(&usedAttempts).Error; err != nil {
		return nil, 0, err
	}
	earnedAttempts := totalCents / lotteryPaymentStepCents
	centsToNextDraw := lotteryPaymentStepCents - totalCents%lotteryPaymentStepCents
	attemptShortfall := max(0, usedAttempts-earnedAttempts)
	if attemptShortfall > (math.MaxInt64-centsToNextDraw)/lotteryPaymentStepCents {
		return nil, 0, ErrLotteryQualification
	}
	return &LotteryPaymentProgress{
		TotalPaidCents:  totalCents,
		CentsToNextDraw: centsToNextDraw + attemptShortfall*lotteryPaymentStepCents,
	}, max(0, earnedAttempts-usedAttempts), nil
}

type LotteryPaymentProgress struct {
	TotalPaidCents  int64 `json:"total_paid_cents"`
	CentsToNextDraw int64 `json:"cents_to_next_draw"`
}

type LotteryAttemptHistoryItem struct {
	Id        int    `json:"id"`
	Source    string `json:"source"`
	Count     int    `json:"count"`
	Reason    string `json:"reason"`
	CreatedAt int64  `json:"created_at"`
}

type LotteryAttemptHistoryPage struct {
	Items    []LotteryAttemptHistoryItem `json:"items"`
	Total    int64                       `json:"total"`
	Page     int                         `json:"page"`
	PageSize int                         `json:"page_size"`
}

func GetLotteryAttemptHistoryPage(userID, page, pageSize int, now time.Time) (*LotteryAttemptHistoryPage, error) {
	page, pageSize = normalizeLotteryHistoryPage(page, pageSize)
	var activity LotteryActivity
	if err := DB.Where("name = ?", PaymentLotteryName).Take(&activity).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	payments := legacyLotteryPayments(DB, userID, activity, now.Unix()).
		Select("id, ? AS source, 1 AS count, ? AS reason, complete_time AS created_at", LotteryAttemptSourcePayment, "")
	if activity.Id == 0 {
		payments = payments.Where("1 = 0")
	}
	grants := DB.Model(&LotteryAttemptGrant{}).Where("user_id = ?", userID).
		Select("id, ? AS source, count, reason, created_at", LotteryAttemptSourceAdminGrant)
	// GORM has no UNION builder; both subqueries retain parameter binding.
	query := DB.Table("(? UNION ALL ?) AS attempt_history", payments, grants)
	var cumulative []LotteryAttemptHistoryItem
	if _, err := cumulativeLotteryPaymentCents(DB, userID, activity, now.Unix(), func(item LotteryAttemptHistoryItem) {
		cumulative = append(cumulative, item)
	}); err != nil {
		return nil, err
	}
	result := &LotteryAttemptHistoryPage{
		Items: make([]LotteryAttemptHistoryItem, 0), Page: page, PageSize: pageSize,
	}
	if err := query.Count(&result.Total).Error; err != nil {
		return nil, err
	}
	result.Total += int64(len(cumulative))
	if int64(page-1) > result.Total/int64(pageSize) {
		return result, nil
	}
	offset := (page - 1) * pageSize
	// At most len(cumulative) rows can move older records down in the merged page.
	start := max(0, offset-len(cumulative))
	if err := query.Order("created_at DESC, source ASC, id DESC").
		Offset(start).Limit(offset - start + pageSize).Scan(&result.Items).Error; err != nil {
		return nil, err
	}
	if len(cumulative) > 0 {
		items := append(result.Items, cumulative...)
		slices.SortFunc(items, func(left, right LotteryAttemptHistoryItem) int {
			if order := cmp.Compare(right.CreatedAt, left.CreatedAt); order != 0 {
				return order
			}
			if order := cmp.Compare(left.Source, right.Source); order != 0 {
				return order
			}
			return cmp.Compare(right.Id, left.Id)
		})
		offset = min(offset-start, len(items))
		result.Items = items[offset:min(offset+pageSize, len(items))]
	}
	return result, nil
}

func initializeLotteryPaymentAmountRule(effectiveAt int64) error {
	return DB.Model(&LotteryActivity{}).
		Where("name = ? AND payment_amount_start_at = 0", PaymentLotteryName).
		UpdateColumn("payment_amount_start_at", effectiveAt).Error
}

// EnsurePaymentLotteryTx creates the permanent pool as part of its first
// configuration save. Unique naming also serializes concurrent first saves.
func EnsurePaymentLotteryTx(tx *gorm.DB, operatorID int) (*LotteryActivity, error) {
	now := common.GetTimestamp()
	seed := LotteryActivity{
		Name: PaymentLotteryName, StartAt: now, EndAt: 253402300799,
		ConsumeStartAt: now, ConsumeEndAt: 253402300799,
		PaymentAmountStartAt: now,
		Status:               LotteryActivityDraft, MaxAttempts: 1,
		CreatedBy: operatorID, UpdatedBy: operatorID, CreatedAt: now, UpdatedAt: now,
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&seed).Error; err != nil {
		return nil, err
	}
	var activity LotteryActivity
	if err := lockForUpdate(tx).Where("name = ?", PaymentLotteryName).First(&activity).Error; err != nil {
		return nil, err
	}
	return &activity, nil
}

func IsPaymentLottery(activityID int) (bool, error) {
	var activity LotteryActivity
	if err := DB.Select("id, name").First(&activity, activityID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, ErrLotteryNotFound
		}
		return false, err
	}
	return activity.Name == PaymentLotteryName, nil
}

func paymentLotteryView(activity LotteryActivity, version LotteryVersion, prizes []LotteryVersionPrizeView, userID int, now time.Time) (*LotteryActivityView, error) {
	acceptedAt := now.Unix()
	var remaining int64
	if err := legacyLotteryPayments(DB, userID, activity, acceptedAt).
		Where("id NOT IN (?)", usedLotteryPayments(DB, userID)).
		Count(&remaining).Error; err != nil {
		return nil, err
	}
	paymentProgress, cumulative, err := cumulativeLotteryPaymentStatus(DB, userID, activity, acceptedAt)
	if err != nil {
		return nil, err
	}
	remaining += cumulative
	var granted int64
	if err := DB.Model(&LotteryAttemptGrant{}).Where("user_id = ?", userID).
		Select("COALESCE(SUM(remaining), 0)").Scan(&granted).Error; err != nil {
		return nil, err
	}
	remaining += granted
	status, reason := "ineligible", "payment_required"
	if remaining > 0 {
		status, reason = "eligible", "eligible"
	}
	if activity.Status == LotteryActivityPaused {
		status, reason = LotteryActivityPaused, "activity_paused"
	}
	return &LotteryActivityView{
		Activity: activity, Version: version, Prizes: prizes,
		Qualification: LotteryQualification{Eligible: remaining > 0, Reason: reason, CheckedAt: acceptedAt},
		BusinessDate:  LotteryBusinessDate(now), RemainingAttempts: int(remaining),
		PaymentProgress: paymentProgress,
		Status:          status, EligibilityReason: reason,
	}, nil
}
