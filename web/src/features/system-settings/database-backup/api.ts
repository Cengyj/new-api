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
import { api } from '@/lib/api'
import { authResult } from '@/lib/secure-verification'
import {
  getServerErrorSources,
  getServerErrorStatus,
  requireServerSuccess,
} from '@/lib/server-error-message'

import type {
  BackupConfig,
  BackupConfigInput,
  BackupConnectionInput,
  BackupStatus,
  BackupTask,
  PreflightResult,
} from './types'

const BASE = '/api/database-backup'
const STATUS_TIMEOUT = 30_000

export async function getBackupStatus(
  signal?: AbortSignal
): Promise<BackupStatus> {
  // TanStack Query deduplicates active reads and gives each refetch a new signal.
  const response = await api.get(`${BASE}/status`, {
    signal,
    timeout: STATUS_TIMEOUT,
    disableDuplicate: true,
  })
  const status: BackupStatus = requireServerSuccess(response.data).data
  return {
    ...status,
    backups: status.backups ?? [],
    tasks: status.tasks ?? [],
    clearable_task_ids: status.clearable_task_ids ?? [],
  }
}

export async function clearBackupLogs(
  taskIDs: string[]
): Promise<{ deleted_count: number }> {
  const response = await api.post(`${BASE}/logs/clear`, { task_ids: taskIDs })
  return requireServerSuccess(response.data).data
}

export async function getBackupTask(
  id: string,
  signal: AbortSignal
): Promise<BackupTask | null> {
  try {
    const response = await api.get(`${BASE}/tasks/${encodeURIComponent(id)}`, {
      signal,
      timeout: STATUS_TIMEOUT,
      disableDuplicate: true,
    })
    return requireServerSuccess(response.data).data
  } catch (error) {
    // A different administrator can clear a finished task between polls.
    if (
      getServerErrorStatus(error) === 400 &&
      getServerErrorSources(error).some(
        (source) => source.message_key === 'Backup task was not found'
      )
    ) {
      return null
    }
    throw error
  }
}

export async function saveBackupConfig(
  config: BackupConfigInput
): Promise<BackupConfig> {
  const response = await api.put(`${BASE}/config`, config)
  return requireServerSuccess(response.data).data
}

export async function testBackupConnection(
  config: BackupConnectionInput
): Promise<void> {
  const response = await api.post(`${BASE}/test-connection`, config)
  requireServerSuccess(response.data)
}

export async function listBackupBuckets(
  config: BackupConnectionInput
): Promise<{ buckets: string[]; manual_entry_required: boolean }> {
  const {
    account_id,
    jurisdiction,
    access_key_id,
    secret_access_key,
    revision,
  } = config
  const response = await api.post(`${BASE}/buckets`, {
    account_id,
    jurisdiction,
    access_key_id,
    secret_access_key,
    revision,
  })
  const result = requireServerSuccess(response.data).data
  return { ...result, buckets: result.buckets ?? [] }
}

export type BackupAction =
  | 'refresh'
  | 'backup'
  | 'local-repair'
  | 'local-reupload'

export async function startBackupAction(
  action: BackupAction
): Promise<BackupTask> {
  const response = await api.post(`${BASE}/${action}`, {})
  return requireServerSuccess(response.data).data
}

export async function startRestorePreflight(
  backupID: string
): Promise<PreflightResult> {
  const response = await api.post(`${BASE}/restore/preflight`, {
    backup_id: backupID,
  })
  return requireServerSuccess(response.data).data
}

export async function getRestorePreflight(
  id: string,
  signal?: AbortSignal,
  afterSubmission = false
): Promise<PreflightResult> {
  const response = await api.get(
    `${BASE}/restore/preflight/${encodeURIComponent(id)}`,
    {
      signal,
      timeout: STATUS_TIMEOUT,
      disableDuplicate: true,
      // Restoring invalidates the old session. Let the read-only status view
      // explain that boundary instead of redirecting a pending confirmation.
      skipAuthRefresh: afterSubmission,
      skipErrorHandler: afterSubmission,
    }
  )
  return requireServerSuccess(response.data).data
}

export function executeRestore(
  preflightID: string,
  proofToken: string,
  signal?: AbortSignal
): Promise<BackupTask> {
  return authResult(
    api.post(
      `${BASE}/restore/execute`,
      { preflight_id: preflightID },
      {
        headers: { 'X-Security-Proof': proofToken },
        singleUseAuthorization: true,
        skipErrorHandler: true,
        // A lost response must lead to read-only reconciliation instead of
        // trapping the confirmation indefinitely. This only bounds the wait;
        // an accepted restore continues under the executor's recovery rules.
        timeout: 30_000,
        signal,
      }
    )
  )
}

export async function getRestoreStatus(
  id: string,
  signal?: AbortSignal
): Promise<BackupTask> {
  const response = await api.get(
    `${BASE}/restore-status/${encodeURIComponent(id)}`,
    {
      signal,
      timeout: STATUS_TIMEOUT,
      skipAuthRefresh: true,
      skipErrorHandler: true,
      disableDuplicate: true,
    }
  )
  return requireServerSuccess(response.data).data
}
