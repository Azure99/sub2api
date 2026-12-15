import { beforeEach, describe, expect, it, vi } from 'vitest'
import type { AdminDataImportResult, AdminDataPayload } from '@/types'

const { post } = vi.hoisted(() => ({
  post: vi.fn()
}))

vi.mock('@/api/client', () => ({
  apiClient: { post }
}))

import { importData } from '@/api/admin/accounts'

describe('admin account data import API', () => {
  beforeEach(() => {
    post.mockReset()
  })

  it('sends the operation option with the unchanged export data to the import endpoint', async () => {
    const exportedData: AdminDataPayload = {
      exported_at: '2026-12-14T00:00:00Z',
      proxies: [],
      accounts: [{
        name: 'migrated-device',
        platform: 'openai',
        type: 'oauth',
        credentials: {
          access_token: 'fixture-access-token',
          refresh_token: 'fixture-refresh-token'
        },
        extra: {
          codex_fingerprint_mode: 'device',
          codex_fingerprint_seed: '11111111-1111-4111-8111-111111111111'
        },
        concurrency: 1,
        priority: 0
      }]
    }
    const result: AdminDataImportResult = {
      proxy_created: 0,
      proxy_reused: 0,
      proxy_failed: 0,
      account_created: 1,
      account_failed: 0
    }
    post.mockResolvedValue({ data: result })

    expect(await importData({
      data: exportedData,
      skip_default_group_bind: true,
      preserve_device_identity: true
    })).toEqual(result)

    expect(post).toHaveBeenCalledTimes(1)
    expect(post).toHaveBeenCalledWith('/admin/accounts/data', {
      data: exportedData,
      skip_default_group_bind: true,
      preserve_device_identity: true
    })
  })
})
