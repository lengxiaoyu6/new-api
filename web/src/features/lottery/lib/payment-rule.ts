import type { TFunction, i18n as I18n } from 'i18next'

import { INTERFACE_LANGUAGE_OPTIONS } from '@/i18n/languages'

const formerPaymentRules = [
  'Each successful online payment grants one draw. Unused draws carry over.',
  'Earn one draw per CNY 15 paid via Epay or PerPay. Leftover amounts and unused draws carry over.',
]

export function paymentLotteryRule(
  t: TFunction,
  translations: I18n,
  configuredRule?: string
): string {
  const rule = configuredRule?.trim()
  if (
    rule &&
    !formerPaymentRules.some(
      (formerRule) =>
        rule === formerRule ||
        INTERFACE_LANGUAGE_OPTIONS.some(
          ({ code }) =>
            translations.getResource(code, 'translation', formerRule) === rule
        )
    )
  ) {
    return rule
  }
  return t(
    'Earn one draw per CNY 15 from Epay, PerPay, or qualifying administrator balance top-ups. Leftover amounts and unused draws carry over.'
  )
}
