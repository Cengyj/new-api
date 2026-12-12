/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { act, cleanup, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'
import { createAppQueryClient } from '@/lib/query-client'
import { useAuthStore } from '@/stores/auth-store'

import { RestoreBackupDialog } from '../restore-dialog'
import { isDatabaseRestoreStatusPath } from '../restore-route'
import { DatabaseRestoreStatus } from '../restore-status'
import type { RestorePreflight } from '../types'
import { manifest, renderBackupView, task } from './fixtures'

afterEach(() => {
  cleanup()
  useAuthStore.getState().auth.reset()
  vi.restoreAllMocks()
})

function readyPreflight(): RestorePreflight {
  return {
    preflight_id: 'preflight-1',
    backup_id: manifest.id,
    target_fingerprint: 'target-1',
    target_name: 'gateway',
    manifest,
    expires_at: Math.floor(Date.now() / 1000) + 300,
  }
}

it('disables destructive confirmation while online preflight is still running', async () => {
  const pending = {
    task: { ...task, type: 'database_restore_preflight', phase: 'downloading' },
  }
  vi.spyOn(api, 'get').mockResolvedValue({
    data: { success: true, data: pending },
  })
  const post = vi.spyOn(api, 'post')
  const client = await renderBackupView(
    <RestoreBackupDialog initial={pending} onClose={vi.fn()} />
  )
  expect(
    await screen.findByText('Downloading and verifying backup')
  ).toBeVisible()
  expect(
    screen.getByRole('button', { name: 'Verify identity and restore' })
  ).toBeDisabled()
  expect(post).not.toHaveBeenCalled()
  client.clear()
})

it('loads a completed preflight immediately under the application query freshness policy', async () => {
  const ready = readyPreflight()
  const get = vi.spyOn(api, 'get').mockResolvedValue({
    data: { success: true, data: ready },
  })
  const client = await renderBackupView(
    <RestoreBackupDialog
      initial={{
        task: {
          ...task,
          task_id: ready.preflight_id,
          type: 'database_restore_preflight',
          status: 'succeeded',
          phase: 'awaiting_confirmation',
        },
      }}
      onClose={vi.fn()}
    />,
    createAppQueryClient()
  )
  await waitFor(() =>
    expect(
      screen.getByRole('button', { name: 'Verify identity and restore' })
    ).toBeEnabled()
  )
  expect(get).toHaveBeenCalledWith(
    `/api/database-backup/restore/preflight/${ready.preflight_id}`,
    expect.objectContaining({ disableDuplicate: true })
  )
  client.clear()
})

it('stops displaying and polling a pending preflight after the executor rejects its archive', async () => {
  const pending = {
    task: { ...task, type: 'database_restore_preflight', phase: 'downloading' },
  }
  const get = vi.spyOn(api, 'get').mockRejectedValue({
    response: {
      status: 400,
      data: { message: 'The backup archive is invalid' },
    },
  })
  vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
  try {
    const client = await renderBackupView(
      <RestoreBackupDialog initial={pending} onClose={vi.fn()} />
    )
    expect(
      await screen.findByText('The backup archive is invalid')
    ).toBeVisible()
    expect(
      screen.queryByText(
        'Checking the backup while the database stays online...'
      )
    ).not.toBeInTheDocument()
    expect(
      screen.queryByText('Downloading and verifying backup')
    ).not.toBeInTheDocument()
    expect(
      screen.getByRole('button', { name: 'Verify identity and restore' })
    ).toBeDisabled()
    await act(async () => vi.advanceTimersByTimeAsync(6000))
    expect(get).toHaveBeenCalledTimes(1)
    await userEvent.click(screen.getByRole('button', { name: 'Retry' }))
    expect(get).toHaveBeenCalledTimes(2)
    client.clear()
  } finally {
    vi.useRealTimers()
  }
})

it('binds the one-use restore authorization to the displayed backup, target and preflight', async () => {
  const ready = readyPreflight()
  vi.spyOn(api, 'get').mockImplementation(async (url) => ({
    data: {
      success: true,
      data:
        url === '/api/verify/methods'
          ? {
              scope: 'database.restore',
              methods: [{ method: 'password', available: true }],
              oauth_providers: [],
              password_encryption_enabled: false,
            }
          : ready,
    },
  }))
  const post = vi.spyOn(api, 'post').mockImplementation(async (url) => {
    if (url === '/api/verify') {
      return {
        data: {
          success: true,
          data: {
            proof_token: 'one-use-proof',
            expires_at: ready.expires_at,
            method: 'password',
            scope: 'database.restore',
          },
        },
      }
    }
    return { data: { success: false, message: 'Restore request rejected' } }
  })
  const client = await renderBackupView(
    <RestoreBackupDialog initial={ready} onClose={vi.fn()} />
  )
  const user = userEvent.setup()
  expect(await screen.findByText('gateway')).toBeVisible()
  await user.click(
    screen.getByRole('button', { name: 'Verify identity and restore' })
  )
  await user.type(
    await screen.findByLabelText('Password', { selector: 'input' }),
    'correct-password'
  )
  await user.click(screen.getByRole('button', { name: 'Verify' }))
  await waitFor(() =>
    expect(post).toHaveBeenCalledWith(
      '/api/database-backup/restore/execute',
      { preflight_id: ready.preflight_id },
      expect.objectContaining({
        headers: { 'X-Security-Proof': 'one-use-proof' },
        singleUseAuthorization: true,
      })
    )
  )
  expect(post).toHaveBeenCalledWith(
    '/api/verify',
    expect.objectContaining({
      scope: 'database.restore',
      context: {
        backup_id: manifest.id,
        target_fingerprint: ready.target_fingerprint,
        preflight_id: ready.preflight_id,
      },
    }),
    expect.anything()
  )
  expect(
    post.mock.calls.filter(
      ([url]) => url === '/api/database-backup/restore/execute'
    )
  ).toHaveLength(1)
  client.clear()
})

it('does not allow an expired preflight to start verification', async () => {
  const expired = { ...readyPreflight(), expires_at: 1 }
  vi.spyOn(api, 'get').mockResolvedValue({
    data: { success: true, data: expired },
  })
  const post = vi.spyOn(api, 'post')
  const client = await renderBackupView(
    <RestoreBackupDialog initial={expired} onClose={vi.fn()} />
  )
  expect(
    await screen.findByRole('button', { name: 'Verify identity and restore' })
  ).toBeDisabled()
  expect(
    screen.getByText('Restore preflight expired. Run the checks again.')
  ).toBeVisible()
  expect(
    screen.queryByText(
      'Download, integrity and compatibility checks passed. Confirm to pause writes and restore.'
    )
  ).not.toBeInTheDocument()
  expect(post).not.toHaveBeenCalled()
  client.clear()
})

it.each(['accepted', 'delayed', 'unconfirmed', 'forbidden'] as const)(
  'reconciles a lost restore response as %s without submitting the authorization again',
  async (outcome) => {
    const ready = readyPreflight()
    let submitted = false
    let completed = false
    let submittedReads = 0
    const get = vi.spyOn(api, 'get').mockImplementation(async (url) => {
      if (url === '/api/verify/methods') {
        return {
          data: {
            success: true,
            data: {
              scope: 'database.restore',
              methods: [{ method: 'password', available: true }],
              oauth_providers: [],
              password_encryption_enabled: false,
            },
          },
        }
      }
      if (submitted && outcome === 'forbidden') {
        throw Object.assign(new Error('Access denied'), {
          response: { status: 403, data: { message: 'Access denied' } },
        })
      }
      if (submitted) submittedReads++
      return {
        data: {
          success: true,
          data:
            submitted &&
            (outcome === 'accepted' ||
              (outcome === 'delayed' && submittedReads > 1))
              ? {
                  task: {
                    ...task,
                    task_id: 'accepted-restore',
                    type: 'database_restore',
                    status: completed ? 'succeeded' : 'running',
                    phase: completed ? 'completed' : 'restoring',
                  },
                }
              : ready,
        },
      }
    })
    const post = vi.spyOn(api, 'post').mockImplementation(async (url) => {
      if (url === '/api/verify') {
        return {
          data: {
            success: true,
            data: {
              proof_token: 'one-use-proof',
              expires_at: ready.expires_at,
              method: 'password',
              scope: 'database.restore',
            },
          },
        }
      }
      submitted = true
      throw new Error('Connection lost')
    })
    const refresh = vi.fn(async () => undefined)
    const queryClient = createAppQueryClient()
    queryClient.setDefaultOptions({
      ...queryClient.getDefaultOptions(),
      mutations: { retry: 1, retryDelay: 0 },
    })
    const client = await renderBackupView(
      <RestoreBackupDialog
        initial={ready}
        onClose={vi.fn()}
        onRefresh={refresh}
      />,
      queryClient
    )
    const user = userEvent.setup()
    await user.click(
      await screen.findByRole('button', { name: 'Verify identity and restore' })
    )
    await user.type(
      await screen.findByLabelText('Password', { selector: 'input' }),
      'correct-password'
    )
    await user.click(screen.getByRole('button', { name: 'Verify' }))
    const refreshButton = await screen.findByRole('button', {
      name: 'Refresh status',
    })
    expect(
      screen.queryByRole('button', { name: 'Verify identity and restore' })
    ).not.toBeInTheDocument()
    if (outcome === 'accepted' || outcome === 'delayed') {
      expect(
        await screen.findByText('Restoring the database', {}, { timeout: 4000 })
      ).toBeVisible()
      completed = true
    } else if (outcome === 'forbidden') {
      expect(await screen.findByText('Access denied')).toBeVisible()
      expect(screen.getByRole('button', { name: 'Sign In' })).toHaveAttribute(
        'href',
        '/sign-in'
      )
    } else {
      expect(
        await screen.findByText(
          'The restore request has no confirmed result yet. Refresh status or check the backup logs before starting another restore.'
        )
      ).toBeVisible()
    }
    await waitFor(() => expect(refreshButton).toBeEnabled())
    await user.click(refreshButton)
    if (outcome === 'accepted' || outcome === 'delayed') {
      expect(await screen.findByText('Completed')).toBeVisible()
    }
    expect(refresh).toHaveBeenCalled()
    expect(get).toHaveBeenCalledWith(
      `/api/database-backup/restore/preflight/${ready.preflight_id}`,
      expect.objectContaining({ skipAuthRefresh: true, skipErrorHandler: true })
    )
    expect(
      get.mock.calls.filter(([url]) => url.includes('/restore/preflight/'))
        .length
    ).toBeGreaterThanOrEqual(2)
    expect(
      post.mock.calls.filter(
        ([url]) => url === '/api/database-backup/restore/execute'
      )
    ).toHaveLength(1)
    client.clear()
  }
)

it('reopens a consumed preflight as read-only progress and preserves that boundary after a read fails', async () => {
  const pending = { task: { ...task, type: 'database_restore_preflight' } }
  vi.spyOn(api, 'get')
    .mockResolvedValueOnce({
      data: {
        success: true,
        data: {
          task: {
            ...task,
            type: 'database_restore',
            phase: 'refreshing',
            error: 'Database restored; some nodes are waiting to resume',
          },
        },
      },
    })
    .mockRejectedValue({ response: { status: 503 } })
  const post = vi.spyOn(api, 'post')
  const client = await renderBackupView(
    <RestoreBackupDialog initial={pending} onClose={vi.fn()} />
  )
  expect(
    await screen.findByText(
      'Database restored; some nodes are waiting to resume'
    )
  ).toBeVisible()
  await userEvent.click(screen.getByRole('button', { name: 'Refresh status' }))
  expect(
    await screen.findByText(
      'Restore status is temporarily unavailable or this access has expired.'
    )
  ).toBeVisible()
  expect(
    screen.queryByRole('button', { name: 'Verify identity and restore' })
  ).not.toBeInTheDocument()
  expect(post).not.toHaveBeenCalled()
  client.clear()
})

it('does not submit a restore when preflight expires during identity verification', async () => {
  const ready = readyPreflight()
  vi.spyOn(api, 'get').mockImplementation(async (url) => ({
    data: {
      success: true,
      data:
        url === '/api/verify/methods'
          ? {
              scope: 'database.restore',
              methods: [{ method: 'password', available: true }],
              oauth_providers: [],
              password_encryption_enabled: false,
            }
          : ready,
    },
  }))
  const post = vi.spyOn(api, 'post').mockImplementation(async () => {
    vi.spyOn(Date, 'now').mockReturnValue(ready.expires_at * 1000 + 1)
    return {
      data: {
        success: true,
        data: {
          proof_token: 'expired-preflight-proof',
          expires_at: ready.expires_at + 300,
          method: 'password',
          scope: 'database.restore',
        },
      },
    }
  })
  const client = await renderBackupView(
    <RestoreBackupDialog initial={ready} onClose={vi.fn()} />
  )
  const user = userEvent.setup()
  await user.click(
    await screen.findByRole('button', { name: 'Verify identity and restore' })
  )
  await user.type(
    await screen.findByLabelText('Password', { selector: 'input' }),
    'correct-password'
  )
  await user.click(screen.getByRole('button', { name: 'Verify' }))
  expect(
    await screen.findByText('Restore preflight expired. Run the checks again.')
  ).toBeVisible()
  expect(
    post.mock.calls.some(
      ([url]) => url === '/api/database-backup/restore/execute'
    )
  ).toBe(false)
  client.clear()
})

it('cancels the restore confirmation with Escape without requesting authorization', async () => {
  const ready = readyPreflight()
  vi.spyOn(api, 'get').mockResolvedValue({
    data: { success: true, data: ready },
  })
  const post = vi.spyOn(api, 'post')
  const close = vi.fn()
  const client = await renderBackupView(
    <RestoreBackupDialog initial={ready} onClose={close} />
  )
  expect(await screen.findByRole('alertdialog')).toHaveAccessibleName(
    'Restore main database'
  )
  await userEvent.keyboard('{Escape}')
  expect(close).toHaveBeenCalledOnce()
  expect(post).not.toHaveBeenCalled()
  client.clear()
})

it('uses only the restricted status endpoint after refreshing a restore progress page', async () => {
  const get = vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: {
        ...task,
        type: 'database_restore',
        status: 'succeeded',
        phase: 'committed',
        result: 'Database restored',
      },
    },
  })
  const client = await renderBackupView(
    <DatabaseRestoreStatus id='restore-one' />
  )
  expect(await screen.findByText('Restore committed')).toBeVisible()
  expect(get).toHaveBeenCalledWith(
    '/api/database-backup/restore-status/restore-one',
    expect.objectContaining({ skipAuthRefresh: true, skipErrorHandler: true })
  )
  expect(
    get.mock.calls.every(
      ([url]) => url === '/api/database-backup/restore-status/restore-one'
    )
  ).toBe(true)
  expect(
    screen.getByText(
      'Sign in again to access the restored database and current backup settings.'
    )
  ).toBeVisible()
  client.clear()
})

it('revalidates the progress cookie before revealing a cached receipt on remount', async () => {
  const client = createAppQueryClient()
  client.setQueryData(['database-restore-status', 'restore-one'], {
    ...task,
    type: 'database_restore',
    status: 'succeeded',
    phase: 'completed',
    result: 'Private previous receipt',
  })
  const get = vi
    .spyOn(api, 'get')
    .mockRejectedValue({ response: { status: 401 } })
  await renderBackupView(<DatabaseRestoreStatus id='restore-one' />, client)
  expect(screen.queryByText('Private previous receipt')).not.toBeInTheDocument()
  expect(
    await screen.findByText(
      'Restore status is temporarily unavailable or this access has expired.'
    )
  ).toBeVisible()
  expect(get).toHaveBeenCalledExactlyOnceWith(
    '/api/database-backup/restore-status/restore-one',
    expect.objectContaining({
      skipAuthRefresh: true,
      timeout: expect.any(Number),
    })
  )
  client.clear()
})

it('removes the previous restore progress when the read-only grant expires', async () => {
  vi.spyOn(api, 'get')
    .mockResolvedValueOnce({
      data: { success: true, data: { ...task, phase: 'committed' } },
    })
    .mockRejectedValue({ response: { status: 401 } })
  const client = await renderBackupView(
    <DatabaseRestoreStatus id='restore-one' />
  )
  expect(await screen.findByText('Restore committed')).toBeVisible()
  await userEvent.click(screen.getByRole('button', { name: 'Refresh status' }))
  expect(
    await screen.findByText(
      'Restore status is temporarily unavailable or this access has expired.'
    )
  ).toBeVisible()
  expect(screen.queryByText('Restore committed')).not.toBeInTheDocument()
  client.clear()
})

it('limits the bootstrap exemption to one restore-status route', () => {
  expect(isDatabaseRestoreStatusPath('/database-backup/restore/one')).toBe(true)
  expect(isDatabaseRestoreStatusPath('/database-backup/restore')).toBe(false)
  expect(
    isDatabaseRestoreStatusPath('/system-settings/operations/database-backup')
  ).toBe(false)
  expect(
    isDatabaseRestoreStatusPath('/database-backup/restore/one/config')
  ).toBe(false)
})
