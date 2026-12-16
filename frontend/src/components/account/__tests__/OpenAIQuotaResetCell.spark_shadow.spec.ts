import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { defineComponent, h, shallowRef } from 'vue'
import OpenAIQuotaResetCell from '../OpenAIQuotaResetCell.vue'
import ConfirmDialog from '@/components/common/ConfirmDialog.vue'
import type { Account } from '@/types'
import { refreshOpenAIQuota, resetOpenAIQuota, type OpenAIQuotaRefreshResult, type OpenAIQuotaResetResult } from '@/api/admin/accounts'

vi.mock('@/api/admin/accounts', () => ({
  refreshOpenAIQuota: vi.fn(),
  resetOpenAIQuota: vi.fn(),
  refreshOpenAIReferrals: vi.fn(),
  sendOpenAIReferralInvite: vi.fn(),
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string, params?: Record<string, unknown>) =>
        params?.time ? `${key}:${params.time}` : params?.count ? `${key}:${params.count}` : key,
    }),
  }
})

// 缓存水合会丢弃已过期的重置卡，因此缓存类用例必须使用未来时间。
const FUTURE_EXPIRY_EARLY = '2099-07-03T04:05:06Z'
const FUTURE_EXPIRY_LATE = '2099-07-05T04:05:06Z'
const PAST_EXPIRY = '2020-07-03T04:05:06Z'

function makeAccount(overrides: Partial<Account>): Account {
  return {
    id: 1,
    name: 'acc',
    platform: 'openai',
    type: 'oauth',
    proxy_id: null,
    concurrency: 3,
    priority: 50,
    status: 'active',
    error_message: null,
    last_used_at: null,
    expires_at: null,
    auto_pause_on_expired: false,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    schedulable: true,
    rate_limited_at: null,
    rate_limit_reset_at: null,
    overload_until: null,
    temp_unschedulable_until: null,
    temp_unschedulable_reason: null,
    session_window_start: null,
    session_window_end: null,
    session_window_status: null,
    ...overrides,
  }
}

// 第二个按钮(橙色)是 reset 按钮::disabled="resetting||loading||!canReset" :title="resetButtonTitle"
const resetButton = (wrapper: ReturnType<typeof mount>) =>
  wrapper.findAll('button')[1]

beforeEach(() => {
  vi.mocked(refreshOpenAIQuota).mockReset()
  vi.mocked(resetOpenAIQuota).mockReset()
})

describe('OpenAIQuotaResetCell — Codex 点数', () => {
  const points = (wrapper: ReturnType<typeof mount>) => wrapper.get('[data-testid="codex-credits"]')
  const balance = { has_credits: true, unlimited: false, balance: '12345678901234567890.0123' }

  it.each([
    { name: 'decimal precision', credits: balance, expected: balance.balance },
    { name: 'zero', credits: { has_credits: false, unlimited: false, balance: '0' }, expected: '0' },
    { name: 'unlimited takes precedence', credits: { has_credits: false, unlimited: true, balance: null }, expected: 'admin.accounts.openaiQuotaReset.pointsUnlimited' },
    { name: 'hidden balance', credits: { has_credits: true, unlimited: false, balance: null }, expected: 'admin.accounts.openaiQuotaReset.pointsAvailable' },
    { name: 'invalid balance', credits: { has_credits: true, unlimited: false, balance: 'NaN' }, expected: 'admin.accounts.openaiQuotaReset.pointsAvailable' },
    { name: 'absent credits', credits: undefined, expected: '—' },
    { name: 'null credits', credits: null, expected: '—' },
  ])('queries and displays $name independently of reset cards', async ({ credits, expected }) => {
    vi.mocked(refreshOpenAIQuota).mockResolvedValue({
      credits, fetched_at: 1770000000, cache_persisted: false, credits_cache_persisted: true,
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account: makeAccount({}) } })
    expect(points(wrapper).text()).toContain('—')
    await points(wrapper).trigger('click')
    await flushPromises()
    expect(refreshOpenAIQuota).toHaveBeenCalledWith(1)
    expect(points(wrapper).text()).toContain(expected)
    expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
    expect(resetOpenAIQuota).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('rehydrates points with their query timestamp without an upstream request', () => {
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account: makeAccount({
      extra: { codex_credits_snapshot: { credits: balance, fetched_at: 1770000000 } },
    }) } })
    expect(points(wrapper).text()).toContain(balance.balance)
    expect(points(wrapper).attributes('title')).toContain('admin.accounts.openaiQuotaReset.pointsUpdatedAt:')
    expect(refreshOpenAIQuota).not.toHaveBeenCalled()
    expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
    wrapper.unmount()
  })

  it('keeps the last balance on a request failure, but clears it on a successful unknown response', async () => {
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account: makeAccount({
      extra: { codex_credits_snapshot: { credits: balance, fetched_at: 1770000000 } },
    }) } })
    vi.mocked(refreshOpenAIQuota).mockRejectedValueOnce(new Error('network unavailable'))
    await points(wrapper).trigger('click')
    await flushPromises()
    expect(points(wrapper).text()).toContain(balance.balance)
    expect(wrapper.text()).toContain('network unavailable')

    vi.mocked(refreshOpenAIQuota).mockResolvedValueOnce({ fetched_at: 1770000001, cache_persisted: true, credits_cache_persisted: true })
    await points(wrapper).trigger('click')
    await flushPromises()
    expect(points(wrapper).text()).toContain('—')
    expect(wrapper.text()).not.toContain(balance.balance)
    wrapper.unmount()
  })

  it('reports a points-cache write failure while displaying the live balance', async () => {
    vi.mocked(refreshOpenAIQuota).mockResolvedValue({
      credits: balance, fetched_at: 1770000000, cache_persisted: true, credits_cache_persisted: false,
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account: makeAccount({}) } })
    await points(wrapper).trigger('click')
    await flushPromises()
    expect(points(wrapper).text()).toContain(balance.balance)
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.pointsCachePersistFailed')
    wrapper.unmount()
  })

  it('does not apply a pending response to another account row', async () => {
    let resolve!: (value: OpenAIQuotaRefreshResult) => void
    vi.mocked(refreshOpenAIQuota).mockReturnValue(new Promise((done) => { resolve = done }))
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account: makeAccount({}) } })
    await points(wrapper).trigger('click')
    expect(points(wrapper).attributes('disabled')).toBeDefined()
    await wrapper.setProps({ account: makeAccount({ id: 2 }) })
    resolve({ credits: balance, fetched_at: 1770000000, cache_persisted: true, credits_cache_persisted: true })
    await flushPromises()
    expect(points(wrapper).text()).toContain('—')
    expect(points(wrapper).attributes('disabled')).toBeUndefined()
    wrapper.unmount()
  })
})

describe('OpenAIQuotaResetCell — 外审 F6:影子禁用重置', () => {
  it('影子账号(parent_account_id 非空)的 reset 按钮被禁用且提示在母账号重置', () => {
    const account = makeAccount({ parent_account_id: 100 })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    const btn = resetButton(wrapper)
    expect(btn.attributes('disabled')).toBeDefined()
    expect(btn.attributes('title')).toBe('admin.accounts.openaiQuotaReset.resetTooltipShadow')
    wrapper.unmount()
  })

  it('普通账号(无 parent_account_id)未查询时禁用原因是「需先查询」而非影子提示', () => {
    const account = makeAccount({ parent_account_id: null })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    const btn = resetButton(wrapper)
    // 未加载数据时本就 disabled(无次数),但提示语必须是 needQuery,不得是 shadow 提示。
    expect(btn.attributes('title')).toBe('admin.accounts.openaiQuotaReset.resetTooltipNeedQuery')
    wrapper.unmount()
  })

  it('从账号 extra 缓存恢复重置卡次数和到期时间', () => {
    const account = makeAccount({
      parent_account_id: null,
      extra: {
        codex_reset_credit_snapshot: {
          available_count: 2,
          credits: [
            { expires_at: FUTURE_EXPIRY_LATE },
            { expires_at: FUTURE_EXPIRY_EARLY },
          ],
        },
      },
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    expect(refreshOpenAIQuota).not.toHaveBeenCalled()
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.count')
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    expect(wrapper.text()).toContain('+1')
    expect(resetButton(wrapper).attributes('disabled')).toBeUndefined()
    wrapper.unmount()
  })

  it('缓存中的重置卡全部过期时视为未知,不点亮重置入口', () => {
    const account = makeAccount({
      parent_account_id: null,
      extra: {
        codex_reset_credit_snapshot: {
          available_count: 1,
          credits: [{ expires_at: PAST_EXPIRY }],
        },
      },
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    const btn = resetButton(wrapper)
    expect(btn.attributes('disabled')).toBeDefined()
    expect(btn.attributes('title')).toBe('admin.accounts.openaiQuotaReset.resetTooltipNeedQuery')
    wrapper.unmount()
  })

  it('缓存次数向未过期的明细数量收敛', () => {
    const account = makeAccount({
      parent_account_id: null,
      extra: {
        codex_reset_credit_snapshot: {
          available_count: 3,
          credits: [
            { expires_at: PAST_EXPIRY },
            { expires_at: FUTURE_EXPIRY_EARLY },
          ],
        },
      },
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.count1')
    expect(wrapper.text()).not.toContain('+1')
    expect(resetButton(wrapper).attributes('disabled')).toBeUndefined()
    wrapper.unmount()
  })

  it('查询后默认折叠为最早到期时间,点击 +N 展开完整列表', async () => {
    vi.mocked(refreshOpenAIQuota).mockResolvedValue({
      rate_limit_reset_credits: {
        available_count: 3,
        credits: [
          { expires_at: '2026-07-05T04:05:06Z' },
          { expires_at: '2026-07-03T04:05:06Z' },
          { expires_at: 'not-a-date' },
        ],
      },
      fetched_at: 1770000000,
      cache_persisted: true,
    })

    const account = makeAccount({ parent_account_id: null })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    await wrapper.findAll('button')[0].trigger('click')
    await flushPromises()

    expect(refreshOpenAIQuota).toHaveBeenCalledWith(1)
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    expect(wrapper.text()).toContain('+2')
    expect(wrapper.text()).not.toContain('not-a-date')

    const toggle = wrapper.find('[data-testid="reset-credit-expiry-toggle"]')
    expect(toggle.exists()).toBe(true)
    expect(toggle.attributes('aria-expanded')).toBe('false')
    await toggle.trigger('click')

    expect(toggle.attributes('aria-expanded')).toBe('true')
    expect(wrapper.find('[data-testid="reset-credit-expiry-details"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('not-a-date')
    expect(wrapper.text()).not.toContain('undefined')
    wrapper.unmount()
  })

  it('只有一张重置卡时不显示展开按钮', async () => {
    vi.mocked(refreshOpenAIQuota).mockResolvedValue({
      rate_limit_reset_credits: {
        available_count: 1,
        credits: [
          { expires_at: '2026-07-03T04:05:06Z' },
        ],
      },
      fetched_at: 1770000000,
      cache_persisted: true,
    })

    const account = makeAccount({ parent_account_id: null })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    await wrapper.findAll('button')[0].trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="reset-credit-expiry-toggle"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="reset-credit-expiry-details"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    wrapper.unmount()
  })

  // 快照写库被拒绝(上游未返回到期明细)不得吞掉这次成功的上游读取,
  // 否则次数永远显示不出来、重置入口被永久禁用。
  it('快照持久化失败时仍显示实时次数并给出警告', async () => {
    vi.mocked(refreshOpenAIQuota).mockResolvedValue({
      rate_limit_reset_credits: { available_count: 2 },
      fetched_at: 1770000000,
      cache_persisted: false,
    })

    const account = makeAccount({ parent_account_id: null })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    await wrapper.findAll('button')[0].trigger('click')
    await flushPromises()

    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.count2')
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.refreshCachePersistFailed')
    expect(resetButton(wrapper).attributes('disabled')).toBeUndefined()
    wrapper.unmount()
  })

  it('重置成功后直接使用响应中的最新缓存并回传恢复后的账号', async () => {
    const recoveredAccount = makeAccount({
      parent_account_id: null,
      status: 'active',
      error_message: null,
    })
    vi.mocked(resetOpenAIQuota).mockResolvedValue({
      code: 'success',
      windows_reset: 1,
      cache_refreshed: true,
      account_state_recovered: true,
      quota: {
        credits: { has_credits: true, unlimited: false, balance: '999.25' },
        rate_limit_reset_credits: {
          available_count: 0,
          credits: [],
        },
        fetched_at: 1770000000,
      },
      account: recoveredAccount,
    })
    const account = makeAccount({
      parent_account_id: null,
      extra: {
        codex_reset_credit_snapshot: {
          available_count: 1,
          credits: [{ expires_at: FUTURE_EXPIRY_EARLY }],
        },
      },
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    await resetButton(wrapper).trigger('click')
    wrapper.findComponent(ConfirmDialog).vm.$emit('confirm')
    await flushPromises()

    expect(resetOpenAIQuota).toHaveBeenCalledWith(1)
    expect(refreshOpenAIQuota).not.toHaveBeenCalled()
    expect(wrapper.get('[data-testid="codex-credits"]').text()).toContain('999.25')
    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.resetSuccess')
    expect(wrapper.emitted('account-updated')).toEqual([[recoveredAccount]])
    wrapper.unmount()
  })

  // 缓存回读失败不影响「账号状态已恢复」这一主目标:恢复后的账号行必须照常回传,
  // 否则列表会继续显示已经不存在的限流状态。
  it('缓存刷新失败时仍回传恢复后的账号并把次数标为未知', async () => {
    const recoveredAccount = makeAccount({
      parent_account_id: null,
      status: 'active',
      rate_limit_reset_at: null,
    })
    vi.mocked(resetOpenAIQuota).mockResolvedValue({
      code: 'success',
      windows_reset: 1,
      cache_refreshed: false,
      account_state_recovered: true,
      warning_code: 'reset_credit_cache_refresh_failed',
      account: recoveredAccount,
    })
    const account = makeAccount({
      parent_account_id: null,
      extra: {
        codex_reset_credit_snapshot: {
          available_count: 1,
          credits: [{ expires_at: FUTURE_EXPIRY_EARLY }],
        },
      },
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    await resetButton(wrapper).trigger('click')
    wrapper.findComponent(ConfirmDialog).vm.$emit('confirm')
    await flushPromises()

    expect(refreshOpenAIQuota).not.toHaveBeenCalled()
    // 次数未知时撤下旧明细，重置入口保持禁用直到取得新观察。
    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.count1')
    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.resetCacheRefreshFailed')
    expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
    expect(wrapper.emitted('account-updated')).toEqual([[recoveredAccount]])
    wrapper.unmount()
  })

  it('账号状态恢复失败时停止后续步骤并提示手动恢复', async () => {
    vi.mocked(resetOpenAIQuota).mockResolvedValue({
      code: 'success',
      windows_reset: 1,
      cache_refreshed: false,
      account_state_recovered: false,
      warning_code: 'account_state_recovery_failed',
    })
    const account = makeAccount({
      parent_account_id: null,
      extra: {
        codex_reset_credit_snapshot: {
          available_count: 1,
          credits: [{ expires_at: FUTURE_EXPIRY_EARLY }],
        },
      },
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    await resetButton(wrapper).trigger('click')
    wrapper.findComponent(ConfirmDialog).vm.$emit('confirm')
    await flushPromises()

    expect(refreshOpenAIQuota).not.toHaveBeenCalled()
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.resetAccountRecoveryFailed')
    expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
    expect(wrapper.emitted('account-updated')).toBeUndefined()
    wrapper.unmount()
  })

  it('waits for a query started after confirmation opens before allowing a reset', async () => {
    let completeQuery!: (result: OpenAIQuotaRefreshResult) => void
    const pendingQuery = new Promise<OpenAIQuotaRefreshResult>((resolve) => {
      completeQuery = resolve
    })
    vi.mocked(refreshOpenAIQuota).mockReturnValue(pendingQuery)
    vi.mocked(resetOpenAIQuota).mockResolvedValue({
      code: 'success',
      windows_reset: 1,
      cache_refreshed: false,
      account_state_recovered: false,
      warning_code: 'account_state_recovery_failed',
    })
    const account = makeAccount({
      extra: {
        codex_reset_credit_snapshot: {
          available_count: 1,
          credits: [{ expires_at: FUTURE_EXPIRY_EARLY }],
        },
      },
    })
    const wrapper = mount(OpenAIQuotaResetCell, {
      props: { account },
      attachTo: document.body,
      global: { stubs: { teleport: true } },
    })

    try {
      const rowResetButton = wrapper.findAll('button').find((button) =>
        button.text() === 'admin.accounts.openaiQuotaReset.reset'
      )
      expect(rowResetButton).toBeDefined()
      await rowResetButton!.trigger('click')
      const confirmation = wrapper.get('[role="dialog"]')
      const confirmButton = confirmation.findAll('button').find((button) =>
        button.text() === 'admin.accounts.openaiQuotaReset.reset'
      )
      expect(confirmButton).toBeDefined()

      const queryButton = wrapper.get<HTMLButtonElement>('[data-testid="codex-credits"]')
      queryButton.element.focus()
      expect(document.activeElement).toBe(queryButton.element)
      await queryButton.trigger('click')
      expect(refreshOpenAIQuota).toHaveBeenCalledTimes(1)
      expect(confirmation.exists()).toBe(true)
      await confirmButton!.trigger('click')
      await flushPromises()

      expect(resetOpenAIQuota).not.toHaveBeenCalled()
      expect(wrapper.find('[role="dialog"]').exists()).toBe(false)
      expect(queryButton.element.disabled).toBe(true)
      completeQuery({
        rate_limit_reset_credits: {
          available_count: 2,
          credits: [
            { expires_at: FUTURE_EXPIRY_EARLY },
            { expires_at: FUTURE_EXPIRY_LATE },
          ],
        },
        fetched_at: 1770000000,
        cache_persisted: true,
      })
      await flushPromises()

      expect(queryButton.element.disabled).toBe(false)
      expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.count2')
      expect(rowResetButton!.attributes('disabled')).toBeUndefined()
      await rowResetButton!.trigger('click')
      const refreshedConfirmation = wrapper.get('[role="dialog"]')
      expect(refreshedConfirmation.text()).toContain('admin.accounts.openaiQuotaReset.confirmMessage:2')
      const refreshedConfirmButton = refreshedConfirmation.findAll('button').find((button) =>
        button.text() === 'admin.accounts.openaiQuotaReset.reset'
      )
      expect(refreshedConfirmButton).toBeDefined()
      await refreshedConfirmButton!.trigger('click')
      await flushPromises()

      expect(resetOpenAIQuota).toHaveBeenCalledTimes(1)
      expect(resetOpenAIQuota).toHaveBeenCalledWith(account.id)
      expect(refreshOpenAIQuota).toHaveBeenCalledTimes(1)
      expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.resetAccountRecoveryFailed')
      expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.count2')
      expect(rowResetButton!.attributes('disabled')).toBeDefined()
    } finally {
      wrapper.unmount()
    }
  })
})

describe('OpenAIQuotaResetCell 自动用卡运行态', () => {
  it.each([
    ['checking', 'checking'],
    ['available', 'available'],
    ['resetting', 'resetting'],
    ['success', 'success'],
    ['no_credit', 'noCredit'],
    ['failed', 'failed'],
  ] as const)('展示 %s 状态且不需要暴露卡标识', (status, labelKey) => {
    const account = makeAccount({
      extra: {
        auto_reset_credit_enabled: true,
        codex_auto_reset_credit_state: {
          status,
          trigger_window: '5h',
          available_count: 1,
          checked_at: '2099-07-03T04:05:06Z',
          error_code: status === 'failed' ? 'RESET_FAILED' : undefined,
        },
      },
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })
    const state = wrapper.get('[data-testid="auto-reset-credit-state"]')
    expect(state.text()).toContain(`admin.accounts.openaiQuotaReset.autoStatus.${labelKey}`)
    expect(state.text()).toContain('5h')
    expect(state.text()).not.toContain('credit_id')
    wrapper.unmount()
  })

  it('开关关闭时不显示历史运行态', () => {
    const account = makeAccount({
      extra: {
        auto_reset_credit_enabled: false,
        codex_auto_reset_credit_state: { status: 'success', available_count: 1 },
      },
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })
    expect(wrapper.find('[data-testid="auto-reset-credit-state"]').exists()).toBe(false)
    wrapper.unmount()
  })
})


describe('OpenAIQuotaResetCell account row updates', () => {
  const initialUpdate = '2026-12-13T00:00:00Z'
  const nextUpdate = '2026-12-13T00:01:00Z'
  const initialBalance = '125.5'
  const liveBalance = '250.75'
  const staleBalance = '999.99'

  function accountWithCredits(): Account {
    return makeAccount({
      updated_at: initialUpdate,
      extra: {
        auto_reset_credit_enabled: true,
        codex_auto_reset_credit_state: { status: 'available' },
        codex_reset_credit_snapshot: {
          available_count: 1,
          credits: [{ expires_at: FUTURE_EXPIRY_EARLY }],
        },
        codex_credits_snapshot: {
          credits: {
            has_credits: true,
            unlimited: false,
            balance: initialBalance,
          },
          fetched_at: 1797120000,
        },
      },
    })
  }

  function controlledPromise<Result>() {
    let resolve!: (result: Result) => void
    let reject!: (error: Error) => void
    const promise = new Promise<Result>((complete, fail) => {
      resolve = complete
      reject = fail
    })
    return { promise, resolve, reject }
  }

  function liveQuota(): OpenAIQuotaRefreshResult {
    return {
      fetched_at: 1797120060,
      credits: {
        has_credits: true,
        unlimited: false,
        balance: liveBalance,
      },
      rate_limit_reset_credits: { available_count: 2 },
      cache_persisted: false,
      credits_cache_persisted: false,
    }
  }

  it.each(['zero', 'removed'] as const)('rehydrates changed snapshots for the same account: %s', async (snapshotChange) => {
    const account = accountWithCredits()
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })
    const nextAccount = structuredClone(account)
    nextAccount.updated_at = nextUpdate
    nextAccount.extra!.codex_auto_reset_credit_state = { status: 'success' }
    if (snapshotChange === 'zero') {
      nextAccount.extra!.codex_reset_credit_snapshot = {
        available_count: 0,
        credits: [],
      }
      nextAccount.extra!.codex_credits_snapshot = {
        credits: {
          has_credits: false,
          unlimited: false,
          balance: '0',
        },
        fetched_at: 1797120060,
      }
    } else {
      delete nextAccount.extra!.codex_reset_credit_snapshot
      delete nextAccount.extra!.codex_credits_snapshot
    }

    await resetButton(wrapper).trigger('click')
    expect(wrapper.findComponent(ConfirmDialog).props('show')).toBe(true)
    await wrapper.setProps({ account: nextAccount })

    const expectedPoints = snapshotChange === 'zero' ? '0' : '—'
    expect(wrapper.get('[data-testid="codex-credits"]').text()).toBe(`admin.accounts.openaiQuotaReset.points ${expectedPoints}`)
    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.count1')
    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    expect(wrapper.get('[data-testid="auto-reset-credit-state"]').text()).toContain('autoStatus.success')
    expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
    expect(wrapper.findComponent(ConfirmDialog).props('show')).toBe(false)
    expect(refreshOpenAIQuota).not.toHaveBeenCalled()
    expect(resetOpenAIQuota).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('keeps a successful unpersisted query when the same snapshots arrive with a newer row version', async () => {
    const account = accountWithCredits()
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })
    vi.mocked(refreshOpenAIQuota).mockResolvedValue(liveQuota())
    await wrapper.get('[data-testid="codex-credits"]').trigger('click')
    await flushPromises()
    await resetButton(wrapper).trigger('click')
    expect(wrapper.findComponent(ConfirmDialog).props('show')).toBe(true)

    const nextAccount = structuredClone(account)
    nextAccount.updated_at = nextUpdate
    nextAccount.notes = 'updated note'
    await wrapper.setProps({ account: nextAccount })

    expect(wrapper.get('[data-testid="codex-credits"]').text()).toContain(liveBalance)
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.count2')
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.refreshCachePersistFailed')
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.pointsCachePersistFailed')
    expect(resetButton(wrapper).attributes('disabled')).toBeUndefined()
    expect(wrapper.findComponent(ConfirmDialog).props('show')).toBe(false)
    expect(refreshOpenAIQuota).toHaveBeenCalledTimes(1)
    expect(resetOpenAIQuota).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it.each(['reset credits', 'points'] as const)('only replaces the changed %s snapshot after an unpersisted live query', async (changedSnapshot) => {
    const account = accountWithCredits()
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })
    vi.mocked(refreshOpenAIQuota).mockResolvedValue(liveQuota())
    await wrapper.get('[data-testid="codex-credits"]').trigger('click')
    await flushPromises()

    const nextAccount = structuredClone(account)
    nextAccount.updated_at = nextUpdate
    if (changedSnapshot === 'reset credits') {
      nextAccount.extra!.codex_reset_credit_snapshot = {
        available_count: 0,
        credits: [],
      }
    } else {
      nextAccount.extra!.codex_credits_snapshot = {
        credits: {
          has_credits: false,
          unlimited: false,
          balance: '0',
        },
        fetched_at: 1797120060,
      }
    }
    await wrapper.setProps({ account: nextAccount })

    if (changedSnapshot === 'reset credits') {
      expect(wrapper.get('[data-testid="codex-credits"]').text()).toContain(liveBalance)
      expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.pointsCachePersistFailed')
      expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.refreshCachePersistFailed')
      expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
    } else {
      expect(wrapper.get('[data-testid="codex-credits"]').text()).toBe('admin.accounts.openaiQuotaReset.points 0')
      expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.count2')
      expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.refreshCachePersistFailed')
      expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.pointsCachePersistFailed')
      expect(resetButton(wrapper).attributes('disabled')).toBeUndefined()
    }
    expect(refreshOpenAIQuota).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })

  it.each(['success', 'failure'] as const)('discards a late query %s after the same account advances', async (outcome) => {
    const pendingQuery = controlledPromise<OpenAIQuotaRefreshResult>()
    vi.mocked(refreshOpenAIQuota).mockReturnValue(pendingQuery.promise)
    const account = accountWithCredits()
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })
    await wrapper.get('[data-testid="codex-credits"]').trigger('click')

    const nextAccount = structuredClone(account)
    nextAccount.updated_at = nextUpdate
    nextAccount.extra!.codex_reset_credit_snapshot = {
      available_count: 0,
      credits: [],
    }
    await wrapper.setProps({ account: nextAccount })
    expect(wrapper.get('[data-testid="codex-credits"]').attributes('disabled')).toBeDefined()
    expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
    if (outcome === 'success') {
      pendingQuery.resolve({
        ...liveQuota(),
        credits: {
          has_credits: true,
          unlimited: false,
          balance: staleBalance,
        },
      })
    } else {
      pendingQuery.reject(new Error('stale query failed'))
    }
    await flushPromises()

    expect(wrapper.get('[data-testid="codex-credits"]').text()).toContain(initialBalance)
    expect(wrapper.get('[data-testid="codex-credits"]').attributes('disabled')).toBeUndefined()
    expect(wrapper.text()).not.toContain(staleBalance)
    expect(wrapper.text()).not.toContain('stale query failed')
    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.count2')
    expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
    expect(refreshOpenAIQuota).toHaveBeenCalledTimes(1)
    expect(resetOpenAIQuota).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it.each([
    {
      description: 'same timestamp snapshot update',
      replaceSnapshots: true,
      rowVersions: [],
      expectedBalance: '0',
    },
    {
      description: 'version changes away and back',
      replaceSnapshots: false,
      rowVersions: [nextUpdate, initialUpdate],
      expectedBalance: initialBalance,
    },
  ] as const)('keeps a pending query invalidated after $description', async ({ replaceSnapshots, rowVersions, expectedBalance }) => {
    const pendingQuery = controlledPromise<OpenAIQuotaRefreshResult>()
    vi.mocked(refreshOpenAIQuota).mockReturnValue(pendingQuery.promise)
    const account = accountWithCredits()
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })
    await wrapper.get('[data-testid="codex-credits"]').trigger('click')
    if (replaceSnapshots) {
      const nextAccount = structuredClone(account)
      nextAccount.extra!.codex_reset_credit_snapshot = {
        available_count: 0,
        credits: [],
      }
      nextAccount.extra!.codex_credits_snapshot = {
        credits: {
          has_credits: false,
          unlimited: false,
          balance: '0',
        },
        fetched_at: 1797120060,
      }
      await wrapper.setProps({ account: nextAccount })
    }
    for (const version of rowVersions) {
      const nextAccount = structuredClone(account)
      nextAccount.updated_at = version
      await wrapper.setProps({ account: nextAccount })
    }
    expect(wrapper.get('[data-testid="codex-credits"]').attributes('disabled')).toBeDefined()
    pendingQuery.resolve(liveQuota())
    await flushPromises()

    expect(wrapper.get('[data-testid="codex-credits"]').text()).toBe(`admin.accounts.openaiQuotaReset.points ${expectedBalance}`)
    expect(wrapper.get('[data-testid="codex-credits"]').attributes('disabled')).toBeUndefined()
    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.count2')
    expect(refreshOpenAIQuota).toHaveBeenCalledTimes(1)
    expect(resetOpenAIQuota).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it.each(['success', 'failure'] as const)('does not let an older query %s release a newer request after the row changes away and back', async (outcome) => {
    const oldQuery = controlledPromise<OpenAIQuotaRefreshResult>()
    const currentQuery = controlledPromise<OpenAIQuotaRefreshResult>()
    vi.mocked(refreshOpenAIQuota)
      .mockReturnValueOnce(oldQuery.promise)
      .mockReturnValueOnce(currentQuery.promise)
    const account = accountWithCredits()
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })
    await wrapper.get('[data-testid="codex-credits"]').trigger('click')
    await wrapper.setProps({ account: makeAccount({ id: 2 }) })
    await wrapper.setProps({ account })
    await wrapper.get('[data-testid="codex-credits"]').trigger('click')

    if (outcome === 'success') {
      oldQuery.resolve(liveQuota())
    } else {
      oldQuery.reject(new Error('Old query failed'))
    }
    await flushPromises()
    expect(wrapper.text()).not.toContain('Old query failed')
    expect(wrapper.get('[data-testid="codex-credits"]').text()).toContain(initialBalance)
    expect(wrapper.get('[data-testid="codex-credits"]').attributes('disabled')).toBeDefined()
    expect(resetButton(wrapper).attributes('disabled')).toBeDefined()

    currentQuery.resolve(liveQuota())
    await flushPromises()
    expect(wrapper.get('[data-testid="codex-credits"]').text()).toContain(liveBalance)
    expect(wrapper.get('[data-testid="codex-credits"]').attributes('disabled')).toBeUndefined()
    expect(refreshOpenAIQuota).toHaveBeenCalledTimes(2)
    wrapper.unmount()
  })

  it('keeps reset success feedback when the parent installs the returned account row', async () => {
    const account = accountWithCredits()
    const nextAccount = structuredClone(account)
    nextAccount.updated_at = nextUpdate
    nextAccount.extra!.codex_reset_credit_snapshot = {
      available_count: 0,
      credits: [],
    }
    nextAccount.extra!.codex_credits_snapshot = {
      credits: {
        has_credits: true,
        unlimited: false,
        balance: liveBalance,
      },
      fetched_at: 1797120060,
    }
    vi.mocked(resetOpenAIQuota).mockResolvedValue({
      code: 'success',
      windows_reset: 1,
      cache_refreshed: true,
      account_state_recovered: true,
      quota: {
        ...liveQuota(),
        rate_limit_reset_credits: {
          available_count: 0,
          credits: [],
        },
      },
      account: nextAccount,
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })
    await resetButton(wrapper).trigger('click')
    wrapper.findComponent(ConfirmDialog).vm.$emit('confirm')
    await flushPromises()
    expect(wrapper.emitted('account-updated')).toEqual([[nextAccount]])
    await wrapper.setProps({ account: nextAccount })

    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.resetSuccess')
    expect(wrapper.get('[data-testid="codex-credits"]').text()).toContain(liveBalance)
    expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
    expect(resetOpenAIQuota).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })

  it.each([
    {
      label: 'later minute',
      currentVersion: nextUpdate,
      responseVersion: '2026-12-13T00:02:00Z',
    },
    {
      label: 'later microsecond',
      currentVersion: '2026-12-13T00:01:00.123456Z',
      responseVersion: '2026-12-13T00:01:00.123457Z',
    },
  ])('publishes a newer persisted account independently of the reset request version: $label', async ({ currentVersion, responseVersion }) => {
    const pendingReset = controlledPromise<OpenAIQuotaResetResult>()
    vi.mocked(resetOpenAIQuota).mockReturnValue(pendingReset.promise)
    const account = accountWithCredits()
    const parentAccount = shallowRef(account)
    const parentUpdates: Account[] = []
    const Parent = defineComponent({
      setup() {
        return () => h(OpenAIQuotaResetCell, {
          account: parentAccount.value,
          'onAccount-updated': (updatedAccount: Account) => {
            parentUpdates.push(updatedAccount)
            parentAccount.value = { ...updatedAccount }
          },
        })
      },
    })
    const wrapper = mount(Parent)
    const cell = wrapper.getComponent(OpenAIQuotaResetCell)
    await resetButton(cell).trigger('click')
    cell.findComponent(ConfirmDialog).vm.$emit('confirm')
    await flushPromises()

    const intermediateAccount = structuredClone(account)
    intermediateAccount.updated_at = currentVersion
    intermediateAccount.notes = 'An unrelated edit before the reset completed'
    parentAccount.value = intermediateAccount
    await flushPromises()

    const persistedAccount = structuredClone(intermediateAccount)
    persistedAccount.updated_at = responseVersion
    persistedAccount.extra!.codex_reset_credit_snapshot = {
      available_count: 0,
      credits: [],
    }
    persistedAccount.extra!.codex_credits_snapshot = {
      credits: {
        has_credits: true,
        unlimited: false,
        balance: liveBalance,
      },
      fetched_at: 1797120120,
    }
    pendingReset.resolve({
      code: 'success',
      windows_reset: 1,
      cache_refreshed: true,
      account_state_recovered: true,
      account: persistedAccount,
      quota: {
        ...liveQuota(),
        credits: {
          has_credits: true,
          unlimited: false,
          balance: staleBalance,
        },
      },
    })
    await flushPromises()

    expect(parentUpdates).toEqual([persistedAccount])
    expect(parentAccount.value).toEqual(persistedAccount)
    expect(cell.get('[data-testid="codex-credits"]').text()).toContain(liveBalance)
    expect(cell.text()).not.toContain(staleBalance)
    expect(cell.text()).not.toContain('admin.accounts.openaiQuotaReset.count2')
    expect(resetButton(cell).attributes('disabled')).toBeDefined()
    expect(resetOpenAIQuota).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })

  it.each([
    {
      description: 'unchanged row',
      advanceRow: false,
      replaceResetSnapshot: false,
      responseCode: 'success',
      wantResetAvailable: false,
    },
    {
      description: 'notes update',
      advanceRow: true,
      replaceResetSnapshot: false,
      responseCode: 'ok',
      wantResetAvailable: false,
    },
    {
      description: 'new snapshot',
      advanceRow: true,
      replaceResetSnapshot: true,
      responseCode: 'success',
      wantResetAvailable: true,
    },
  ] as const)('keeps consumed-credit state safe after failed recovery with $description', async ({ advanceRow, replaceResetSnapshot, responseCode, wantResetAvailable }) => {
    const pendingReset = controlledPromise<OpenAIQuotaResetResult>()
    vi.mocked(resetOpenAIQuota).mockReturnValue(pendingReset.promise)
    const account = accountWithCredits()
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })
    await resetButton(wrapper).trigger('click')
    wrapper.findComponent(ConfirmDialog).vm.$emit('confirm')
    await flushPromises()

    if (advanceRow) {
      const nextAccount = structuredClone(account)
      nextAccount.updated_at = nextUpdate
      nextAccount.notes = 'An edit while the reset is pending'
      if (replaceResetSnapshot) {
        nextAccount.extra!.codex_reset_credit_snapshot = {
          available_count: 2,
          credits: [
            { expires_at: FUTURE_EXPIRY_EARLY },
            { expires_at: FUTURE_EXPIRY_LATE },
          ],
        }
      }
      await wrapper.setProps({ account: nextAccount })
    }
    pendingReset.resolve({
      code: responseCode,
      windows_reset: 1,
      cache_refreshed: false,
      account_state_recovered: false,
      warning_code: 'account_state_recovery_failed',
    })
    await flushPromises()

    if (wantResetAvailable) {
      expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.count2')
      expect(resetButton(wrapper).attributes('disabled')).toBeUndefined()
    } else {
      expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.count1')
      expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.expiresAt:')
      expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
    }
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.resetAccountRecoveryFailed')
    expect(wrapper.get('[data-testid="codex-credits"]').text()).toContain(initialBalance)
    expect(wrapper.emitted('account-updated')).toBeUndefined()
    expect(resetOpenAIQuota).toHaveBeenCalledTimes(1)
    expect(refreshOpenAIQuota).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it.each([
    {
      description: 'missing reset credits',
      resetCredits: undefined,
      expectedCount: null,
    },
    {
      description: 'explicitly unknown reset credits',
      resetCredits: null,
      expectedCount: null,
    },
    {
      description: 'known zero reset credits',
      resetCredits: {
        available_count: 0,
        credits: [],
      },
      expectedCount: 0,
    },
  ])('keeps count and expirations consistent for $description', async ({ resetCredits, expectedCount }) => {
    const account = accountWithCredits()
    vi.mocked(refreshOpenAIQuota).mockResolvedValue({
      ...liveQuota(),
      rate_limit_reset_credits: resetCredits,
      cache_persisted: true,
      credits_cache_persisted: true,
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })
    await wrapper.get('[data-testid="codex-credits"]').trigger('click')
    await flushPromises()

    const countLabel = 'admin.accounts.openaiQuotaReset.count'
    const countText = wrapper.get(`button[title^="${countLabel}Tooltip"]`).text().replace(/\s/g, '')
    expect(countText).toBe(expectedCount === null ? countLabel : `${countLabel}${expectedCount}`)
    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
    expect(wrapper.get('[data-testid="codex-credits"]').text()).toContain(liveBalance)
    expect(refreshOpenAIQuota).toHaveBeenCalledTimes(1)
    expect(resetOpenAIQuota).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it.each([
    {
      description: 'unchanged old snapshot',
      independentSnapshot: false,
      returnedZero: false,
    },
    {
      description: 'independent snapshot followed by the old snapshot',
      independentSnapshot: true,
      returnedZero: false,
    },
    {
      description: 'new zero snapshot with an operation warning',
      independentSnapshot: false,
      returnedZero: true,
    },
  ])('keeps the chosen quota and warning through copied parent returns: $description', async ({ independentSnapshot, returnedZero }) => {
    const pendingReset = controlledPromise<OpenAIQuotaResetResult>()
    vi.mocked(resetOpenAIQuota).mockReturnValue(pendingReset.promise)
    const initialAccount = accountWithCredits()
    const parentAccount = shallowRef(initialAccount)
    const parentUpdates: Account[] = []
    const Parent = defineComponent({
      setup() {
        return () => h(OpenAIQuotaResetCell, {
          account: parentAccount.value,
          'onAccount-updated': (updatedAccount: Account) => {
            parentUpdates.push(updatedAccount)
            parentAccount.value = { ...updatedAccount }
          },
        })
      },
    })
    const wrapper = mount(Parent)
    const cell = wrapper.getComponent(OpenAIQuotaResetCell)
    await resetButton(cell).trigger('click')
    cell.findComponent(ConfirmDialog).vm.$emit('confirm')
    await flushPromises()

    const intermediateAccount = structuredClone(initialAccount)
    intermediateAccount.updated_at = nextUpdate
    intermediateAccount.notes = 'An edit while reset post-processing is pending'
    if (independentSnapshot) {
      intermediateAccount.extra!.codex_reset_credit_snapshot = {
        available_count: 2,
        credits: [
          { expires_at: FUTURE_EXPIRY_EARLY },
          { expires_at: FUTURE_EXPIRY_LATE },
        ],
      }
      intermediateAccount.extra!.codex_credits_snapshot = {
        credits: {
          has_credits: true,
          unlimited: false,
          balance: liveBalance,
        },
        fetched_at: 1797120060,
      }
    }
    parentAccount.value = intermediateAccount
    await flushPromises()
    expect(cell.get('[data-testid="codex-credits"]').attributes('disabled')).toBeDefined()

    const returnedAccount = structuredClone(initialAccount)
    returnedAccount.updated_at = '2026-12-13T00:02:00Z'
    returnedAccount.status = 'active'
    if (returnedZero) {
      returnedAccount.extra!.codex_reset_credit_snapshot = {
        available_count: 0,
        credits: [],
      }
    }
    pendingReset.resolve({
      code: 'ok',
      windows_reset: 1,
      cache_refreshed: false,
      account_state_recovered: true,
      warning_code: 'reset_credit_cache_refresh_failed',
      account: returnedAccount,
    })
    await flushPromises()

    expect(parentUpdates).toEqual([returnedAccount])
    expect(parentAccount.value).not.toBe(returnedAccount)
    expect(parentAccount.value.updated_at).toBe(returnedAccount.updated_at)
    expect(cell.text()).toContain('admin.accounts.openaiQuotaReset.resetCacheRefreshFailed')
    expect(cell.text()).not.toContain('admin.accounts.openaiQuotaReset.count1')
    if (independentSnapshot) {
      expect(cell.text()).toContain('admin.accounts.openaiQuotaReset.count2')
      expect(cell.text()).toContain('+1')
      expect(resetButton(cell).attributes('disabled')).toBeUndefined()
      expect(cell.get('[data-testid="codex-credits"]').text()).toContain(liveBalance)
    } else {
      const countLabel = 'admin.accounts.openaiQuotaReset.count'
      const countText = cell.get(`button[title^="${countLabel}Tooltip"]`).text().replace(/\s/g, '')
      expect(countText).toBe(returnedZero ? `${countLabel}0` : countLabel)
      expect(cell.text()).not.toContain('admin.accounts.openaiQuotaReset.expiresAt:')
      expect(resetButton(cell).attributes('disabled')).toBeDefined()
      expect(cell.get('[data-testid="codex-credits"]').text()).toContain(initialBalance)
    }

    // A points-only update at the published row version must not rehydrate its
    // old reset snapshot or erase the reset operation's warning.
    const pointsUpdatedAccount = structuredClone(returnedAccount)
    pointsUpdatedAccount.extra!.codex_credits_snapshot = {
      credits: {
        has_credits: true,
        unlimited: false,
        balance: '300.125',
      },
      fetched_at: 1797120180,
    }
    parentAccount.value = pointsUpdatedAccount
    await flushPromises()
    expect(cell.get('[data-testid="codex-credits"]').text()).toContain('300.125')
    expect(cell.text()).not.toContain('admin.accounts.openaiQuotaReset.count1')
    expect(cell.text()).toContain('admin.accounts.openaiQuotaReset.resetCacheRefreshFailed')
    if (independentSnapshot) {
      expect(cell.text()).toContain('admin.accounts.openaiQuotaReset.count2')
    }

    const laterAccount = structuredClone(pointsUpdatedAccount)
    laterAccount.updated_at = '2026-12-13T00:03:00Z'
    laterAccount.extra!.codex_reset_credit_snapshot = {
      available_count: 1,
      credits: [{ expires_at: FUTURE_EXPIRY_LATE }],
    }
    parentAccount.value = laterAccount
    await flushPromises()
    expect(cell.text()).toContain('admin.accounts.openaiQuotaReset.count1')
    expect(cell.text()).toContain('admin.accounts.openaiQuotaReset.resetCacheRefreshFailed')

    vi.mocked(refreshOpenAIQuota).mockResolvedValue({
      ...liveQuota(),
      cache_persisted: true,
      credits_cache_persisted: true,
    })
    await cell.get('[data-testid="codex-credits"]').trigger('click')
    await flushPromises()
    expect(cell.text()).not.toContain('admin.accounts.openaiQuotaReset.resetCacheRefreshFailed')
    expect(resetOpenAIQuota).toHaveBeenCalledTimes(1)
    expect(refreshOpenAIQuota).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })

  it.each(['success', 'failure'] as const)('does not let an older reset %s change a newer request after an ID switch', async (outcome) => {
    const oldReset = controlledPromise<OpenAIQuotaResetResult>()
    const currentReset = controlledPromise<OpenAIQuotaResetResult>()
    vi.mocked(resetOpenAIQuota)
      .mockReturnValueOnce(oldReset.promise)
      .mockReturnValueOnce(currentReset.promise)
    const account = accountWithCredits()
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })
    await resetButton(wrapper).trigger('click')
    wrapper.findComponent(ConfirmDialog).vm.$emit('confirm')
    await flushPromises()
    await wrapper.setProps({ account: makeAccount({ id: 2 }) })
    await wrapper.setProps({ account })
    await resetButton(wrapper).trigger('click')
    wrapper.findComponent(ConfirmDialog).vm.$emit('confirm')
    await flushPromises()

    if (outcome === 'success') {
      oldReset.resolve({
        code: 'success',
        windows_reset: 1,
        cache_refreshed: false,
        account_state_recovered: false,
        warning_code: 'account_state_recovery_failed',
        account: { ...account, updated_at: nextUpdate },
      })
    } else {
      oldReset.reject(new Error('Old reset failed'))
    }
    await flushPromises()
    expect(wrapper.get('[data-testid="codex-credits"]').attributes('disabled')).toBeDefined()
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.count1')
    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.resetAccountRecoveryFailed')
    expect(wrapper.text()).not.toContain('Old reset failed')
    expect(wrapper.emitted('account-updated')).toBeUndefined()

    currentReset.resolve({
      code: 'success',
      windows_reset: 1,
      cache_refreshed: true,
      account_state_recovered: true,
      quota: {
        ...liveQuota(),
        rate_limit_reset_credits: {
          available_count: 0,
          credits: [],
        },
      },
    })
    await flushPromises()
    expect(wrapper.get('[data-testid="codex-credits"]').attributes('disabled')).toBeUndefined()
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.count0')
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.resetSuccess')
    expect(resetOpenAIQuota).toHaveBeenCalledTimes(2)
    wrapper.unmount()
  })

  it.each(['new timestamp', 'same timestamp'] as const)('discards a late reset result and older account event after a %s snapshot update', async (timestampChange) => {
    const pendingReset = controlledPromise<OpenAIQuotaResetResult>()
    vi.mocked(resetOpenAIQuota).mockReturnValue(pendingReset.promise)
    const account = accountWithCredits()
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })
    await resetButton(wrapper).trigger('click')
    wrapper.findComponent(ConfirmDialog).vm.$emit('confirm')
    await flushPromises()

    const nextAccount = structuredClone(account)
    if (timestampChange === 'new timestamp') {
      nextAccount.updated_at = nextUpdate
    }
    nextAccount.extra!.codex_reset_credit_snapshot = {
      available_count: 0,
      credits: [],
    }
    await wrapper.setProps({ account: nextAccount })
    expect(wrapper.get('[data-testid="codex-credits"]').attributes('disabled')).toBeDefined()
    pendingReset.resolve({
      code: 'success',
      windows_reset: 1,
      cache_refreshed: true,
      account_state_recovered: true,
      quota: liveQuota(),
      account,
    })
    await flushPromises()

    expect(wrapper.get('[data-testid="codex-credits"]').text()).toContain(initialBalance)
    expect(wrapper.get('[data-testid="codex-credits"]').attributes('disabled')).toBeUndefined()
    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.count2')
    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.resetSuccess')
    expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
    expect(wrapper.emitted('account-updated')).toBeUndefined()
    expect(resetOpenAIQuota).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })
})
