import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import { reactive } from 'vue'
import en from '@/i18n/locales/en'
import VersionBadge from '../VersionBadge.vue'

const { performUpdate, restartService, fetchVersion, clearVersionCache, getRollbackVersions, rollback } = vi.hoisted(() => ({
  performUpdate: vi.fn(),
  restartService: vi.fn(),
  fetchVersion: vi.fn(),
  clearVersionCache: vi.fn(),
  getRollbackVersions: vi.fn(),
  rollback: vi.fn()
}))

vi.mock('@/api/admin/system', () => ({
  performUpdate,
  restartService,
  getRollbackVersions,
  rollback
}))
vi.mock('@/stores', () => ({
  useAuthStore: () => ({ isAdmin: true }),
  useAppStore: () => ({
    versionLoading: false,
    currentVersion: '0.2.29',
    latestVersion: '0.2.30',
    get hasUpdate() {
      return versionState.hasUpdate
    },
    releaseInfo: undefined,
    buildType: 'release',
    fetchVersion,
    clearVersionCache
  })
}))
vi.mock('@/composables/useClipboard', () => ({
  useClipboard: () => ({ copied: false, copyToClipboard: vi.fn() })
}))

const versionState = reactive({ hasUpdate: true })
const reload = vi.fn()
const healthFetch = vi.fn<typeof fetch>()

function pendingHealthRequest(_input: RequestInfo | URL, options?: RequestInit): Promise<Response> {
  const signal = options?.signal
  if (!signal) throw new Error('A pending health request must have an abort signal')
  return new Promise((_resolve, reject) => {
    signal.addEventListener('abort', () => reject(new DOMException('Aborted', 'AbortError')), { once: true })
  })
}

async function startRestartFromUpdate() {
  const wrapper = mount(VersionBadge, {
    global: {
      plugins: [createI18n({ legacy: false, locale: 'en', messages: { en } })],
      stubs: { Icon: true, Transition: false }
    }
  })
  await wrapper.get('button').trigger('click')
  const update = wrapper.findAll('button').find(button => button.text() === 'Update Now')
  expect(update).toBeDefined()
  await update!.trigger('click')
  await flushPromises()
  const restart = wrapper.findAll('button').find(button => button.text() === 'Restart Now')
  expect(restart).toBeDefined()
  await restart!.trigger('click')
  await flushPromises()
  return wrapper
}

enableAutoUnmount(afterEach)

beforeEach(() => {
  vi.useFakeTimers()
  vi.setSystemTime(new Date('2026-12-13T00:00:00Z'))
  vi.clearAllMocks()
  versionState.hasUpdate = true
  performUpdate.mockResolvedValue({ need_restart: true })
  restartService.mockResolvedValue({ message: 'Service restart initiated' })
  fetchVersion.mockResolvedValue(undefined)
  getRollbackVersions.mockResolvedValue({
    versions: [{
      version: '0.2.28',
      published_at: '2026-12-12T00:00:00Z'
    }]
  })
  rollback.mockResolvedValue({ need_restart: true })
  vi.stubGlobal('fetch', healthFetch)
  vi.stubGlobal('location', { ...window.location, reload })
})

afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

describe('VersionBadge restart health wait', () => {
  it('keeps waiting beyond twelve seconds after a lost restart response and reloads only when healthy', async () => {
    const healthyAt = Date.now() + 15_000
    restartService.mockRejectedValue({
      status: 0,
      message: 'Network error'
    })
    healthFetch.mockImplementation(async () => ({ ok: Date.now() >= healthyAt }) as Response)
    await startRestartFromUpdate()

    await vi.advanceTimersByTimeAsync(13_000)
    expect(healthFetch).toHaveBeenCalled()
    expect(reload).not.toHaveBeenCalled()
    expect(restartService).toHaveBeenCalledTimes(1)

    await vi.advanceTimersByTimeAsync(2_000)
    expect(reload).toHaveBeenCalledTimes(1)
    expect(restartService).toHaveBeenCalledTimes(1)
    expect(vi.getTimerCount()).toBe(0)
  })

  it('bounds pending health requests and keeps the page with a manual refresh message on timeout', async () => {
    healthFetch.mockImplementation(pendingHealthRequest)
    const wrapper = await startRestartFromUpdate()

    await vi.advanceTimersByTimeAsync(230_001)
    await flushPromises()
    expect(wrapper.get('[role="alert"]').text()).toContain('230 seconds')
    expect(wrapper.get('[role="alert"]').text()).toContain('Refresh this page manually')
    expect(reload).not.toHaveBeenCalled()
    expect(restartService).toHaveBeenCalledTimes(1)
    expect(wrapper.findAll('button').some(button => button.text() === 'Restart Now')).toBe(false)
    expect(vi.getTimerCount()).toBe(0)
  })

  it('shows an explicit HTTP refusal without probing or reloading the healthy original service', async () => {
    restartService.mockRejectedValue({
      status: 409,
      message: 'Another system operation is running'
    })
    healthFetch.mockResolvedValue({ ok: true } as Response)
    const wrapper = await startRestartFromUpdate()

    await vi.advanceTimersByTimeAsync(240_000)
    expect(wrapper.get('[role="alert"]').text()).toBe('Another system operation is running')
    expect(healthFetch).not.toHaveBeenCalled()
    expect(reload).not.toHaveBeenCalled()
    expect(restartService).toHaveBeenCalledTimes(1)
    expect(vi.getTimerCount()).toBe(0)
  })

  it.each(['update', 'rollback'] as const)('allows restart for a new %s after an earlier HTTP refusal', async (operation) => {
    restartService.mockRejectedValueOnce({
      status: 409,
      message: 'Another system operation is running'
    })
    const wrapper = await startRestartFromUpdate()
    expect(wrapper.get('[role="alert"]').text()).toBe('Another system operation is running')
    expect(restartService).toHaveBeenCalledTimes(1)

    if (operation === 'rollback') {
      versionState.hasUpdate = false
    }
    await wrapper.get('button[title="Refresh"]').trigger('click')
    await flushPromises()
    if (operation === 'update') {
      const update = wrapper.findAll('button').find(button => button.text() === 'Update Now')
      expect(update).toBeDefined()
      await update!.trigger('click')
    } else {
      const rollbackPanel = wrapper.findAll('button').find(button => button.text() === 'Version Rollback')
      expect(rollbackPanel).toBeDefined()
      await rollbackPanel!.trigger('click')
      await flushPromises()
      const version = wrapper.findAll('button').find(button => button.text().includes('v0.2.28'))
      expect(version).toBeDefined()
      await version!.trigger('click')
      const confirm = wrapper.findAll('button').find(button => button.text() === 'Roll back to v0.2.28')
      expect(confirm).toBeDefined()
      await confirm!.trigger('click')
    }
    await flushPromises()

    expect(wrapper.find('[role="alert"]').exists()).toBe(false)
    const restart = wrapper.findAll('button').find(button => button.text() === 'Restart Now')
    expect(restart).toBeDefined()
    expect(restart!.attributes('disabled')).toBeUndefined()
    expect(restartService).toHaveBeenCalledTimes(1)
    expect(healthFetch).not.toHaveBeenCalled()
    expect(reload).not.toHaveBeenCalled()

    await restart!.trigger('click')
    await flushPromises()
    expect(restartService).toHaveBeenCalledTimes(2)
    if (operation === 'update') {
      expect(performUpdate).toHaveBeenCalledTimes(2)
      expect(rollback).not.toHaveBeenCalled()
    } else {
      expect(performUpdate).toHaveBeenCalledTimes(1)
      expect(rollback).toHaveBeenCalledTimes(1)
      expect(rollback).toHaveBeenCalledWith('0.2.28')
    }
  })

  it('keeps refresh disabled while the current restart request is pending', async () => {
    let finishRestart!: (result: { message: string }) => void
    restartService.mockReturnValueOnce(new Promise((resolve) => {
      finishRestart = resolve
    }))
    const wrapper = await startRestartFromUpdate()
    const refresh = wrapper.get('button[title="Refresh"]')

    expect(refresh.attributes('disabled')).toBeDefined()
    await refresh.trigger('click')
    await flushPromises()
    expect(wrapper.findAll('button').some(button => button.text() === 'Update Now')).toBe(false)
    expect(performUpdate).toHaveBeenCalledTimes(1)
    expect(restartService).toHaveBeenCalledTimes(1)
    expect(fetchVersion).toHaveBeenCalledTimes(1)

    finishRestart({ message: 'Service restart initiated' })
    await flushPromises()
  })

  it('ignores an older restart refusal after its deadline and a new restart begin', async () => {
    let rejectOldRestart!: (error: { status: number; message: string }) => void
    restartService.mockReturnValueOnce(new Promise((_resolve, reject) => {
      rejectOldRestart = reject
    }))
    healthFetch.mockResolvedValue({ ok: true } as Response)
    const wrapper = await startRestartFromUpdate()
    await vi.advanceTimersByTimeAsync(230_001)
    expect(wrapper.get('[role="alert"]').text()).toContain('230 seconds')

    await wrapper.get('button[title="Refresh"]').trigger('click')
    const update = wrapper.findAll('button').find(button => button.text() === 'Update Now')
    expect(update).toBeDefined()
    await update!.trigger('click')
    await flushPromises()
    const restart = wrapper.findAll('button').find(button => button.text() === 'Restart Now')
    expect(restart).toBeDefined()
    await restart!.trigger('click')
    await flushPromises()

    rejectOldRestart({
      status: 409,
      message: 'Old restart refusal'
    })
    await flushPromises()
    expect(wrapper.find('[role="alert"]').exists()).toBe(false)
    expect(restartService).toHaveBeenCalledTimes(2)
    expect(reload).not.toHaveBeenCalled()
    await vi.advanceTimersByTimeAsync(8_000)
    expect(healthFetch).toHaveBeenCalledTimes(1)
    expect(reload).toHaveBeenCalledTimes(1)
  })

  it('ignores an older health response after its deadline and a new restart begin', async () => {
    let finishOldHealth!: (response: Response) => void
    healthFetch.mockReturnValueOnce(new Promise((resolve) => {
      finishOldHealth = resolve
    }))
    healthFetch.mockResolvedValue({ ok: true } as Response)
    const wrapper = await startRestartFromUpdate()
    await vi.advanceTimersByTimeAsync(8_000)
    expect(healthFetch).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(222_001)
    expect(wrapper.get('[role="alert"]').text()).toContain('230 seconds')

    await wrapper.get('button[title="Refresh"]').trigger('click')
    const update = wrapper.findAll('button').find(button => button.text() === 'Update Now')
    expect(update).toBeDefined()
    await update!.trigger('click')
    await flushPromises()
    const restart = wrapper.findAll('button').find(button => button.text() === 'Restart Now')
    expect(restart).toBeDefined()
    await restart!.trigger('click')
    await flushPromises()

    finishOldHealth({ ok: true } as Response)
    await flushPromises()
    expect(reload).not.toHaveBeenCalled()
    expect(wrapper.find('[role="alert"]').exists()).toBe(false)
    await vi.advanceTimersByTimeAsync(8_000)
    expect(healthFetch).toHaveBeenCalledTimes(2)
    expect(reload).toHaveBeenCalledTimes(1)
    expect(restartService).toHaveBeenCalledTimes(2)
  })

  it('aborts pending health checks and clears the wait when the component unmounts', async () => {
    const observedRequest: { signal?: AbortSignal | null } = {}
    healthFetch.mockImplementation((input, options) => {
      observedRequest.signal = options?.signal
      return pendingHealthRequest(input, options)
    })
    const wrapper = await startRestartFromUpdate()
    await vi.advanceTimersByTimeAsync(8_000)
    expect(healthFetch).toHaveBeenCalledTimes(1)
    expect(observedRequest.signal?.aborted).toBe(false)

    wrapper.unmount()
    await flushPromises()
    expect(observedRequest.signal?.aborted).toBe(true)
    expect(vi.getTimerCount()).toBe(0)
    await vi.advanceTimersByTimeAsync(240_000)
    expect(healthFetch).toHaveBeenCalledTimes(1)
    expect(reload).not.toHaveBeenCalled()
    expect(restartService).toHaveBeenCalledTimes(1)
  })
})
