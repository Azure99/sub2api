<template>
  <div v-if="visible" class="space-y-1">
    <!--
      Unified action row. Parents that already render their own "local query"
      affordance (e.g. AccountUsageCell's active-sampling refresh) pass it in
      via the #pre-actions slot so the user sees a single row of related
      buttons rather than two near-duplicate "查询" rows.

      The 5h / 7d window bars are deliberately NOT rendered here — the local
      active-sampling display (UsageProgressBar in AccountUsageCell) already
      owns that real estate. This cell queries Codex points and reset credits,
      and lets the operator consume a reset credit if needed.
    -->
    <div class="flex flex-wrap items-center gap-1.5">
      <slot name="pre-actions" />

      <button
        type="button"
        class="inline-flex items-center gap-0.5 rounded px-1.5 py-0.5 text-[10px] font-medium text-blue-600 transition-colors hover:bg-blue-50 disabled:cursor-not-allowed disabled:opacity-50 dark:text-blue-400 dark:hover:bg-blue-900/30"
        :disabled="loading || resetting"
        :title="countButtonTitle"
        @click="handleQuery()"
      >
        <svg
          class="h-2.5 w-2.5"
          :class="{ 'animate-spin': loading }"
          fill="none"
          stroke="currentColor"
          viewBox="0 0 24 24"
        >
          <path
            stroke-linecap="round"
            stroke-linejoin="round"
            stroke-width="2"
            d="M4 4v5h.582m15.356 2A8.001 8.001 0 004.582 9m0 0H9m11 11v-5h-.581m0 0a8.003 8.003 0 01-15.357-2m15.357 2H15"
          />
        </svg>
        {{ t('admin.accounts.openaiQuotaReset.count') }}<span v-if="resetCredits"> {{ availableResetCount }}</span>
      </button>

      <button
        type="button"
        class="inline-flex items-center gap-0.5 rounded px-1.5 py-0.5 text-[10px] font-medium text-orange-600 transition-colors hover:bg-orange-50 disabled:cursor-not-allowed disabled:opacity-50 dark:text-orange-400 dark:hover:bg-orange-900/30"
        :disabled="resetting || loading || !canReset"
        :title="resetButtonTitle"
        @click="openResetConfirm"
      >
        <svg
          class="h-2.5 w-2.5"
          :class="{ 'animate-spin': resetting }"
          fill="none"
          stroke="currentColor"
          viewBox="0 0 24 24"
        >
          <path
            stroke-linecap="round"
            stroke-linejoin="round"
            stroke-width="2"
            d="M20 12a8 8 0 11-2.343-5.657L20 8m0 0V4m0 4h-4"
          />
        </svg>
        {{ t('admin.accounts.openaiQuotaReset.reset') }}
      </button>

      <button
        type="button"
        data-testid="codex-credits"
        class="inline-flex max-w-full items-center gap-1 rounded px-1.5 py-0.5 text-[10px] font-medium text-emerald-700 transition-colors hover:bg-emerald-50 disabled:cursor-not-allowed disabled:opacity-50 dark:text-emerald-400 dark:hover:bg-emerald-900/30"
        :disabled="loading || resetting"
        :title="creditsButtonTitle"
        @click="handleQuery()"
      >
        {{ t('admin.accounts.openaiQuotaReset.points') }}
        <span class="truncate tabular-nums">{{ creditsDisplay }}</span>
      </button>
      <OpenAIReferralCell :account="account" />
    </div>

    <div v-if="creditsCacheWarning" class="text-[10px] text-amber-600 dark:text-amber-400">
      {{ t('admin.accounts.openaiQuotaReset.pointsCachePersistFailed') }}
    </div>

    <div
      v-if="autoResetState"
      class="flex flex-wrap items-center gap-1 text-[10px]"
      data-testid="auto-reset-credit-state"
    >
      <span
        class="inline-flex items-center rounded px-1.5 py-0.5 font-medium"
        :class="autoResetStateClass"
        :title="autoResetState.status === 'resetting' ? t('admin.accounts.openaiQuotaReset.autoResetRegisteredHint') : undefined"
      >
        {{ autoResetStateLabel }}
        <span v-if="autoResetState.trigger_window" class="ml-1 tabular-nums">
          {{ autoResetState.trigger_window }}
        </span>
      </span>
      <span v-if="autoResetState.checked_at" class="text-gray-500 dark:text-gray-400">
        {{ formatResetCreditExpiry(autoResetState.checked_at, 'short') }}
      </span>
      <span
        v-if="autoResetState.error_code"
        class="max-w-full truncate text-red-600 dark:text-red-400"
        :title="autoResetState.error_code"
      >
        {{ autoResetState.error_code }}
      </span>
    </div>

    <div v-if="primaryResetCreditExpiry" class="space-y-1">
      <div class="flex flex-wrap items-center gap-1">
        <span
          class="inline-flex max-w-full items-center rounded bg-gray-100 px-1.5 py-0.5 text-[10px] leading-4 text-gray-600 tabular-nums dark:bg-dark-800 dark:text-gray-300"
          :title="t('admin.accounts.openaiQuotaReset.expiresAtFull', { time: formatResetCreditExpiry(primaryResetCreditExpiry, 'full') })"
        >
          {{ t('admin.accounts.openaiQuotaReset.expiresAt', { time: formatResetCreditExpiry(primaryResetCreditExpiry, 'short') }) }}
        </span>
        <button
          v-if="hiddenResetCreditCount > 0"
          type="button"
          data-testid="reset-credit-expiry-toggle"
          class="inline-flex items-center rounded-full bg-gray-100 px-1.5 py-0.5 text-[10px] font-medium leading-4 text-gray-600 transition-colors hover:bg-gray-200 dark:bg-dark-800 dark:text-gray-300 dark:hover:bg-dark-700"
          :aria-expanded="showResetCreditDetails"
          :aria-label="resetCreditDetailsToggleLabel"
          :title="resetCreditDetailsTitle"
          @click="toggleResetCreditDetails"
        >
          +{{ hiddenResetCreditCount }}
        </button>
      </div>

      <div
        v-if="showResetCreditDetails && resetCreditExpirations.length > 1"
        data-testid="reset-credit-expiry-details"
        class="inline-grid max-w-full gap-0.5 rounded border border-gray-200 bg-white px-1.5 py-1 text-[10px] leading-4 text-gray-600 shadow-sm dark:border-dark-700 dark:bg-dark-900 dark:text-gray-300"
      >
        <span class="sr-only">{{ t('admin.accounts.openaiQuotaReset.expirationDetails') }}</span>
        <span
          v-for="(expiresAt, index) in resetCreditExpirations"
          :key="`${expiresAt}-${index}`"
          class="flex min-w-0 items-center gap-1 tabular-nums"
          :title="t('admin.accounts.openaiQuotaReset.expiresAtFull', { time: formatResetCreditExpiry(expiresAt, 'full') })"
        >
          <span class="h-1 w-1 shrink-0 rounded-full bg-gray-400 dark:bg-dark-500" />
          <span class="truncate">{{ formatResetCreditExpiry(expiresAt, 'short') }}</span>
        </span>
      </div>
    </div>

    <!-- Error / success feedback -->
    <div
      v-if="error"
      class="text-[10px] text-red-600 dark:text-red-400"
      :title="error"
    >
      {{ truncatedError }}
    </div>
    <div
      v-else-if="feedback"
      class="text-[10px]"
      :class="feedback.kind === 'reset-success' ? 'text-emerald-600 dark:text-emerald-400' : 'text-amber-600 dark:text-amber-400'"
    >
      {{ feedbackMessage }}
    </div>

    <ConfirmDialog
      :show="showResetConfirm"
      :title="t('admin.accounts.openaiQuotaReset.confirmTitle')"
      :message="t('admin.accounts.openaiQuotaReset.confirmMessage', { count: availableResetCount })"
      :confirm-text="t('admin.accounts.openaiQuotaReset.reset')"
      :cancel-text="t('common.cancel')"
      danger
      @confirm="confirmReset"
      @cancel="showResetConfirm = false"
    />
  </div>
</template>

<script setup lang="ts">
import { ref, shallowRef, computed, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import type { Account } from '@/types'
import {
  refreshOpenAIQuota,
  resetOpenAIQuota,
  type OpenAIQuotaUsage,
  type OpenAIRateLimitResetCredits,
  type OpenAIQuotaResetResult
} from '@/api/admin/accounts'
import ConfirmDialog from '@/components/common/ConfirmDialog.vue'
import OpenAIReferralCell from '@/components/account/OpenAIReferralCell.vue'

const props = defineProps<{
  account: Account
}>()

const emit = defineEmits<{
  'account-updated': [account: Account]
}>()

const { t } = useI18n()

// Visible only for OpenAI OAuth accounts.
const visible = computed(() => props.account.platform === 'openai' && props.account.type === 'oauth')

type PendingQuotaRequest = Pick<Account, 'id' | 'updated_at'> & { invalidated: boolean }
const pendingQueryRequest = shallowRef<PendingQuotaRequest | null>(null)
const pendingResetRequest = shallowRef<PendingQuotaRequest | null>(null)
const loading = computed(() => pendingQueryRequest.value !== null)
const resetting = computed(() => pendingResetRequest.value !== null)
const error = ref<string | null>(null)
const resetCredits = ref<OpenAIRateLimitResetCredits | null>(null)
type QuotaFeedback =
  | { kind: 'query-warning' }
  | { kind: 'reset-warning'; code: NonNullable<OpenAIQuotaResetResult['warning_code']> }
  | { kind: 'reset-success'; windowsReset: number }
const feedback = ref<QuotaFeedback | null>(null)
const resetWarningMessageKeys: Record<NonNullable<OpenAIQuotaResetResult['warning_code']>, string> = {
  reset_credit_cache_refresh_failed: 'admin.accounts.openaiQuotaReset.resetCacheRefreshFailed',
  account_state_recovery_failed: 'admin.accounts.openaiQuotaReset.resetAccountRecoveryFailed',
  account_state_refresh_failed: 'admin.accounts.openaiQuotaReset.resetAccountRefreshFailed'
}
const feedbackMessage = computed(() => {
  const currentFeedback = feedback.value
  if (!currentFeedback) return ''
  if (currentFeedback.kind === 'query-warning') {
    return t('admin.accounts.openaiQuotaReset.refreshCachePersistFailed')
  }
  if (currentFeedback.kind === 'reset-success') {
    return t('admin.accounts.openaiQuotaReset.resetSuccess', { windows: currentFeedback.windowsReset })
  }
  return t(resetWarningMessageKeys[currentFeedback.code])
})

type PublishedAccountSource = {
  id: number
  updatedAt: string
  resetCreditSnapshot: string | undefined
  creditsSnapshot: string | undefined
}
const readAccountSource = (account: Account): PublishedAccountSource => ({
  id: account.id,
  updatedAt: account.updated_at,
  resetCreditSnapshot: JSON.stringify(account.extra?.codex_reset_credit_snapshot),
  creditsSnapshot: JSON.stringify(account.extra?.codex_credits_snapshot)
})
let publishedAccountSource: PublishedAccountSource | null = null
const showResetConfirm = ref(false)
const showResetCreditDetails = ref(false)
const creditsCacheWarning = ref(false)

const readCachedCredits = (account: Account) => {
  const snapshot = account.extra?.codex_credits_snapshot
  const credits = snapshot?.credits
  if (!credits || typeof credits.has_credits !== 'boolean' || typeof credits.unlimited !== 'boolean') return null
  if (credits.balance != null && typeof credits.balance !== 'string') return null
  return { credits, fetched_at: snapshot.fetched_at }
}
const creditsData = ref(readCachedCredits(props.account))
const creditsDisplay = computed(() => {
  const credits = creditsData.value?.credits
  if (!credits) return '—'
  if (credits.unlimited) return t('admin.accounts.openaiQuotaReset.pointsUnlimited')
  if (!credits.has_credits) return '0'
  const balance = credits.balance?.trim()
  // Keep the upstream decimal string intact, including fractional points.
  if (balance && Number.isFinite(Number(balance)) && Number(balance) >= 0) return balance
  return t('admin.accounts.openaiQuotaReset.pointsAvailable')
})
const creditsButtonTitle = computed(() => {
  const fetchedAt = creditsData.value?.fetched_at
  const refresh = t('admin.accounts.openaiQuotaReset.pointsTooltip')
  if (!fetchedAt || !Number.isFinite(fetchedAt)) return refresh
  return `${refresh}\n${t('admin.accounts.openaiQuotaReset.pointsUpdatedAt', {
    time: new Date(fetchedAt * 1000).toLocaleString()
  })}`
})

const updateCredits = (usage: OpenAIQuotaUsage | null) => {
  creditsData.value = usage?.credits ? { credits: usage.credits, fetched_at: usage.fetched_at } : null
}

type AutoResetCreditState = NonNullable<NonNullable<Account['extra']>['codex_auto_reset_credit_state']>
const validAutoResetStatuses = new Set(['checking', 'available', 'resetting', 'success', 'no_credit', 'failed'])
const autoResetState = computed<AutoResetCreditState | null>(() => {
  if (props.account.extra?.auto_reset_credit_enabled !== true) return null
  const state = props.account.extra?.codex_auto_reset_credit_state
  if (!state || typeof state !== 'object' || !validAutoResetStatuses.has(String(state.status))) return null
  return state
})
const autoResetStateLabel = computed(() => {
  if (!autoResetState.value?.status) return ''
  const keyByStatus: Record<string, string> = {
    checking: 'checking',
    available: 'available',
    resetting: 'resetting',
    success: 'success',
    no_credit: 'noCredit',
    failed: 'failed'
  }
  return t(`admin.accounts.openaiQuotaReset.autoStatus.${keyByStatus[autoResetState.value.status]}`)
})
const autoResetStateClass = computed(() => {
  switch (autoResetState.value?.status) {
    case 'available':
      return 'bg-blue-50 text-blue-700 dark:bg-blue-900/30 dark:text-blue-300'
    case 'success':
      return 'bg-emerald-50 text-emerald-700 dark:bg-emerald-900/30 dark:text-emerald-300'
    case 'no_credit':
    case 'failed':
      return 'bg-red-50 text-red-700 dark:bg-red-900/30 dark:text-red-300'
    case 'resetting':
      return 'bg-orange-50 text-orange-700 dark:bg-orange-900/30 dark:text-orange-300'
    default:
      return 'bg-gray-100 text-gray-600 dark:bg-dark-800 dark:text-gray-300'
  }
})

// Rehydrate the card from the persisted snapshot. Credits that already expired
// are dropped and the count is clamped to what remains: the snapshot has no
// freshness signal, so an unfiltered read would offer to consume credits that no
// longer exist. A snapshot claiming credits with no usable expiration left is
// treated as absent, which keeps the reset button gated on a live query.
const readCachedResetCredits = (account: Account): OpenAIRateLimitResetCredits | null => {
  const cached = account.extra?.codex_reset_credit_snapshot
  if (!cached || typeof cached !== 'object' || Array.isArray(cached)) return null

  const { available_count: count, credits: rawCredits } = cached as {
    available_count?: unknown
    credits?: unknown
  }
  if (typeof count !== 'number' || !Number.isFinite(count)) return null

  const now = Date.now()
  const credits: { expires_at?: string }[] = []
  if (Array.isArray(rawCredits)) {
    for (const credit of rawCredits) {
      if (!credit || typeof credit !== 'object') continue
      const expiresAt = (credit as { expires_at?: unknown }).expires_at
      if (typeof expiresAt !== 'string' || expiresAt.trim() === '') continue
      const expiryTime = new Date(expiresAt).getTime()
      // Unparsable timestamps are kept: they are already rendered verbatim and
      // dropping them would silently understate the available count.
      if (!Number.isNaN(expiryTime) && expiryTime <= now) continue
      credits.push({ expires_at: expiresAt })
    }
  }
  const availableCount = Math.min(Math.max(count, 0), credits.length)
  // A snapshot that claimed credits but has none left is no longer informative;
  // report "unknown" so the operator re-queries instead of trusting it.
  if (count > 0 && availableCount <= 0) return null
  return {
    available_count: availableCount,
    credits
  }
}

resetCredits.value = readCachedResetCredits(props.account)

// 影子账号的额度查询会 resolve 到母账号,但影子本身不支持重置(后端返回 409);
// 重置必须在母账号上进行。前端据此禁用影子的重置入口(外审 F6)。
const isShadow = computed(() => props.account.parent_account_id != null)

const availableResetCount = computed(() => resetCredits.value?.available_count ?? 0)
const resetCreditExpirations = computed(() =>
  (resetCredits.value?.credits ?? [])
    .map((credit) => credit.expires_at?.trim() ?? '')
    .filter((expiresAt) => expiresAt.length > 0)
    .sort(compareResetCreditExpiry)
)
const primaryResetCreditExpiry = computed(() => resetCreditExpirations.value[0] ?? '')
const hiddenResetCreditCount = computed(() => Math.max(resetCreditExpirations.value.length - 1, 0))
const canReset = computed(() => availableResetCount.value > 0 && !isShadow.value)

const resetCreditDetailsTitle = computed(() =>
  resetCreditExpirations.value
    .map((expiresAt) => formatResetCreditExpiry(expiresAt, 'full'))
    .join('\n')
)

const resetCreditDetailsToggleLabel = computed(() => {
  if (showResetCreditDetails.value) {
    return t('admin.accounts.openaiQuotaReset.collapseExpirations')
  }
  return t('admin.accounts.openaiQuotaReset.expandExpirations', { count: hiddenResetCreditCount.value })
})

const resetButtonTitle = computed(() => {
  if (isShadow.value) return t('admin.accounts.openaiQuotaReset.resetTooltipShadow')
  if (!resetCredits.value) return t('admin.accounts.openaiQuotaReset.resetTooltipNeedQuery')
  if (!canReset.value) return t('admin.accounts.openaiQuotaReset.resetTooltipNoCredits')
  return t('admin.accounts.openaiQuotaReset.resetTooltipReady')
})

// "次数" button doubles as the upstream-query trigger and the count display.
// Tooltip differs between "click to load" (unknown credits) and "click to refresh".
const countButtonTitle = computed(() => {
  if (!resetCredits.value) return t('admin.accounts.openaiQuotaReset.countTooltipLoad')
  return t('admin.accounts.openaiQuotaReset.countTooltipRefresh')
})

const truncatedError = computed(() => {
  if (!error.value) return ''
  return error.value.length > 80 ? `${error.value.slice(0, 80)}…` : error.value
})

const getResetCreditExpiryTime = (value: string): number => {
  const time = new Date(value).getTime()
  return Number.isNaN(time) ? Number.POSITIVE_INFINITY : time
}

const compareResetCreditExpiry = (a: string, b: string): number => {
  const diff = getResetCreditExpiryTime(a) - getResetCreditExpiryTime(b)
  if (diff !== 0) return diff
  return a.localeCompare(b)
}

const formatResetCreditExpiry = (value: string, style: 'short' | 'full'): string => {
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return value

  const options: Intl.DateTimeFormatOptions = {
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit'
  }
  if (style === 'full') {
    options.year = 'numeric'
  }

  return new Intl.DateTimeFormat(undefined, options).format(date)
}

const extractErrorMessage = (e: unknown): string => {
  // The project's axios response interceptor (api/client.ts) flattens server
  // errors into { status, code, message, reason, ... } and re-rejects them, so
  // the message lives at the top level rather than under .response.data. Fall
  // back to the raw axios shape for the cancellation/network branches that
  // bypass the flattening, and finally to the generic i18n string.
  const err = e as {
    message?: string
    reason?: string
    response?: { data?: { message?: string; error?: string } }
  }
  return (
    err?.message ||
    err?.reason ||
    err?.response?.data?.message ||
    err?.response?.data?.error ||
    t('common.error')
  )
}

const toggleResetCreditDetails = () => {
  if (hiddenResetCreditCount.value <= 0) return
  showResetCreditDetails.value = !showResetCreditDetails.value
}

const isCurrentAccountRequest = (request: PendingQuotaRequest) => {
  if (request.invalidated) return false
  return props.account.id === request.id && props.account.updated_at === request.updated_at
}

const hasNewerPersistedAccount = (account: Account) => {
  if (account.id !== props.account.id) return false
  const responseUpdatedAt = Date.parse(account.updated_at)
  const currentUpdatedAt = Date.parse(props.account.updated_at)
  if (responseUpdatedAt !== currentUpdatedAt) return responseUpdatedAt > currentUpdatedAt

  // Database timestamps can distinguish updates within one millisecond, which
  // Date.parse truncates. Compare the fractional seconds at equal precision.
  const responseFraction = account.updated_at.match(/\.(\d+)/)?.[1] ?? ''
  const currentFraction = props.account.updated_at.match(/\.(\d+)/)?.[1] ?? ''
  const fractionDigits = Math.max(responseFraction.length, currentFraction.length)
  return responseFraction.padEnd(fractionDigits, '0') > currentFraction.padEnd(fractionDigits, '0')
}

const handleQuery = async () => {
  if (loading.value || resetting.value) return
  const accountAtStart: PendingQuotaRequest = {
    id: props.account.id,
    updated_at: props.account.updated_at,
    invalidated: false
  }
  pendingQueryRequest.value = accountAtStart
  publishedAccountSource = null
  creditsCacheWarning.value = false
  error.value = null
  feedback.value = null
  showResetCreditDetails.value = false
  try {
    const result = await refreshOpenAIQuota(accountAtStart.id)
    if (pendingQueryRequest.value !== accountAtStart) return
    if (!isCurrentAccountRequest(accountAtStart)) return
    updateCredits(result)
    creditsCacheWarning.value = result.credits_cache_persisted === false
    // A successful read remains usable even when its snapshot could not be saved.
    resetCredits.value = result.rate_limit_reset_credits ?? null
    if (!result.cache_persisted) feedback.value = { kind: 'query-warning' }
  } catch (e) {
    if (pendingQueryRequest.value !== accountAtStart) return
    if (!isCurrentAccountRequest(accountAtStart)) return
    error.value = extractErrorMessage(e)
  } finally {
    if (pendingQueryRequest.value === accountAtStart) pendingQueryRequest.value = null
  }
}

const openResetConfirm = () => {
  if (resetting.value || loading.value) return
  if (!canReset.value) {
    error.value = t('admin.accounts.openaiQuotaReset.noCreditsAvailable')
    return
  }
  showResetConfirm.value = true
}

const confirmReset = async () => {
  showResetConfirm.value = false
  if (resetting.value || loading.value) return
  if (!canReset.value) {
    error.value = t('admin.accounts.openaiQuotaReset.noCreditsAvailable')
    return
  }
  const accountAtStart: PendingQuotaRequest = {
    id: props.account.id,
    updated_at: props.account.updated_at,
    invalidated: false
  }
  const resetCreditsAtStart = resetCredits.value
  const sourceAtStart = readAccountSource(props.account)
  pendingResetRequest.value = accountAtStart
  publishedAccountSource = null
  creditsCacheWarning.value = false
  error.value = null
  feedback.value = null
  try {
    const result: OpenAIQuotaResetResult = await resetOpenAIQuota(accountAtStart.id)
    if (pendingResetRequest.value !== accountAtStart) return
    if (props.account.id !== accountAtStart.id) return
    const matchesRequestVersion = isCurrentAccountRequest(accountAtStart)
    let accountToPublish: Account | null = null
    if (result.account?.id === props.account.id) {
      if (matchesRequestVersion || hasNewerPersistedAccount(result.account)) {
        accountToPublish = result.account
      }
    }
    const returnedSource = accountToPublish ? readAccountSource(accountToPublish) : null
    const returnedResetSnapshotChanged = returnedSource !== null &&
      returnedSource.resetCreditSnapshot !== sourceAtStart.resetCreditSnapshot
    const returnedCreditsSnapshotChanged = returnedSource !== null &&
      returnedSource.creditsSnapshot !== sourceAtStart.creditsSnapshot
    const hasIndependentResetObservation = resetCredits.value !== resetCreditsAtStart

    // The final account read and the earlier quota read are distinct observations.
    // An unchanged snapshot in a newer row cannot restore consumed credits.
    if (accountToPublish && returnedResetSnapshotChanged) {
      resetCredits.value = readCachedResetCredits(accountToPublish)
    } else if (matchesRequestVersion && result.cache_refreshed && result.quota) {
      resetCredits.value = result.quota.rate_limit_reset_credits ?? null
    } else if (!hasIndependentResetObservation && result.windows_reset > 0) {
      resetCredits.value = null
    }
    if (accountToPublish && returnedCreditsSnapshotChanged) {
      creditsData.value = readCachedCredits(accountToPublish)
    } else if (matchesRequestVersion && result.quota) {
      updateCredits(result.quota)
    }
    showResetCreditDetails.value = false

    if (result.warning_code) {
      feedback.value = { kind: 'reset-warning', code: result.warning_code }
    } else if (matchesRequestVersion || returnedResetSnapshotChanged) {
      feedback.value = { kind: 'reset-success', windowsReset: result.windows_reset }
    } else if (!hasIndependentResetObservation && result.windows_reset > 0) {
      feedback.value = { kind: 'reset-success', windowsReset: result.windows_reset }
    }

    if (accountToPublish) {
      publishedAccountSource = returnedSource
      emit('account-updated', accountToPublish)
    }
  } catch (e) {
    if (pendingResetRequest.value !== accountAtStart) return
    if (!isCurrentAccountRequest(accountAtStart)) return
    error.value = extractErrorMessage(e)
  } finally {
    if (pendingResetRequest.value === accountAtStart) pendingResetRequest.value = null
  }
}

watch(
  () => readAccountSource(props.account),
  (account, previousAccount) => {
    const accountChanged = account.id !== previousAccount.id
    const versionChanged = accountChanged || account.updatedAt !== previousAccount.updatedAt
    const resetSnapshotChanged = accountChanged || account.resetCreditSnapshot !== previousAccount.resetCreditSnapshot
    const creditsSnapshotChanged = accountChanged || account.creditsSnapshot !== previousAccount.creditsSnapshot
    // Parents copy emitted DTOs. Each snapshot was already considered before
    // emission; match them separately so independent field updates still load.
    const matchesPublishedAccount = publishedAccountSource?.id === account.id &&
      publishedAccountSource.updatedAt === account.updatedAt
    const matchesPublishedResetSnapshot = matchesPublishedAccount &&
      publishedAccountSource?.resetCreditSnapshot === account.resetCreditSnapshot
    const matchesPublishedCreditsSnapshot = matchesPublishedAccount &&
      publishedAccountSource?.creditsSnapshot === account.creditsSnapshot

    // An unrelated row update can carry the same persisted snapshots after a
    // successful query failed to save them. Keep that local result until the
    // corresponding persisted snapshot actually changes.
    if (resetSnapshotChanged && !matchesPublishedResetSnapshot) {
      resetCredits.value = readCachedResetCredits(props.account)
      if (feedback.value?.kind === 'query-warning') feedback.value = null
    }
    if (creditsSnapshotChanged && !matchesPublishedCreditsSnapshot) {
      creditsData.value = readCachedCredits(props.account)
      creditsCacheWarning.value = false
    }
    if (versionChanged || resetSnapshotChanged || creditsSnapshotChanged) {
      // Once invalidated, a pending result stays stale even if a later list
      // refresh happens to restore the same timestamp or snapshot values.
      if (pendingQueryRequest.value) pendingQueryRequest.value.invalidated = true
      if (pendingResetRequest.value) pendingResetRequest.value.invalidated = true
      // Confirmation was based on an older row. Require the operator to inspect
      // the current state before consuming a reset credit.
      showResetConfirm.value = false
      showResetCreditDetails.value = false
    }
    if (accountChanged) {
      error.value = null
      feedback.value = null
      publishedAccountSource = null
      pendingQueryRequest.value = null
      pendingResetRequest.value = null
    }
    // Same-account requests stay busy until they settle, even if their result
    // belongs to an older version. A row refresh must not enable a second reset.
  }
)

watch(
  resetCreditExpirations,
  () => {
    if (hiddenResetCreditCount.value <= 0) {
      showResetCreditDetails.value = false
    }
  }
)
</script>
