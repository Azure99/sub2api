import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import OpenAIQuotaResetCell from '../OpenAIQuotaResetCell.vue'
import enAccounts from '@/i18n/locales/en/admin/accounts'
import zhAccounts from '@/i18n/locales/zh/admin/accounts'
import { refreshOpenAIQuota, resetOpenAIQuota } from '@/api/admin/accounts'
import type { Account } from '@/types'

vi.mock('@/api/admin/accounts', () => ({
  refreshOpenAIQuota: vi.fn(),
  resetOpenAIQuota: vi.fn(),
  refreshOpenAIReferrals: vi.fn(),
  sendOpenAIReferralInvite: vi.fn()
}))

function accountWithRegisteredAttempt(): Account {
  return {
    id: 1,
    name: 'OAuth account',
    platform: 'openai',
    type: 'oauth',
    proxy_id: null,
    concurrency: 1,
    priority: 0,
    status: 'active',
    error_message: null,
    last_used_at: null,
    expires_at: null,
    auto_pause_on_expired: false,
    created_at: '2026-12-13T00:00:00Z',
    updated_at: '2026-12-13T00:00:00Z',
    schedulable: true,
    rate_limited_at: null,
    rate_limit_reset_at: null,
    overload_until: null,
    temp_unschedulable_until: null,
    temp_unschedulable_reason: null,
    session_window_start: null,
    session_window_end: null,
    session_window_status: null,
    extra: {
      auto_reset_credit_enabled: true,
      auto_reset_credit_5h_disabled: true,
      auto_reset_credit_7d_disabled: false,
      codex_auto_reset_credit_state: {
        status: 'resetting',
        trigger_window: '5h',
        available_count: 1
      }
    }
  }
}

describe('OpenAIQuotaResetCell registered automatic attempts', () => {
  it.each([
    { locale: 'zh', accounts: zhAccounts, expectedRegisteredLabel: '自动兑换已登记' },
    { locale: 'en', accounts: enAccounts, expectedRegisteredLabel: 'Auto-reset attempt registered' }
  ])('shows the registration fact and keeps subsequent results in $locale', async ({ locale, accounts, expectedRegisteredLabel }) => {
    const translations = accounts.accounts.openaiQuotaReset
    const i18n = createI18n({
      legacy: false,
      locale,
      missingWarn: false,
      fallbackWarn: false,
      messages: {
        [locale]: {
          admin: {
            accounts: {
              openaiQuotaReset: {
                autoStatus: {
                  resetting: () => translations.autoStatus.resetting,
                  success: () => translations.autoStatus.success
                },
                autoResetRegisteredHint: () => translations.autoResetRegisteredHint
              }
            }
          }
        }
      }
    })
    const account = accountWithRegisteredAttempt()
    const original = structuredClone(account)
    const wrapper = mount(OpenAIQuotaResetCell, {
      props: { account },
      global: {
        plugins: [i18n],
        stubs: { ConfirmDialog: true, OpenAIReferralCell: true }
      }
    })
    const state = wrapper.get('[data-testid="auto-reset-credit-state"]')
    expect(state.text()).toContain(expectedRegisteredLabel)
    expect(state.get('[title]').attributes('title')).toBe(translations.autoResetRegisteredHint)
    expect(account).toEqual(original)

    const success = structuredClone(account)
    success.extra!.codex_auto_reset_credit_state!.status = 'success'
    await wrapper.setProps({ account: success })
    expect(state.text()).toContain(translations.autoStatus.success)
    expect(state.find('[title]').exists()).toBe(false)
    expect(success.extra!.codex_auto_reset_credit_state!.status).toBe('success')

    await wrapper.setProps({ account })
    expect(state.text()).toContain(expectedRegisteredLabel)
    expect(account).toEqual(original)
    expect(wrapper.emitted('account-updated')).toBeUndefined()
    expect(refreshOpenAIQuota).not.toHaveBeenCalled()
    expect(resetOpenAIQuota).not.toHaveBeenCalled()
    wrapper.unmount()
  })
})
