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
import { getServerErrorStatus } from '@/lib/server-error-message'

import { hasR2ConnectionConfig, hasUploadLimits } from './config-schema'
import type { BackupStatus, BackupTask } from './types'

export function isBackupTaskActive(task?: BackupTask): boolean {
  return task?.status === 'pending' || task?.status === 'running'
}

export function backupAccessDenied(error: unknown): boolean {
  const status = getServerErrorStatus(error)
  return status === 401 || status === 403
}

export function backupUploadUnavailableReason(
  status: BackupStatus,
  busy: boolean
): string | undefined {
  if (busy) return 'A database backup operation is in progress.'
  if (!hasR2ConnectionConfig(status.config)) {
    return 'Complete the R2 connection settings.'
  }
  if (!hasUploadLimits(status.config)) {
    return 'Backup capacity and daily limit must be positive integers'
  }
  if (!status.database.supported) {
    return (
      status.database.reason ||
      'The current database or backup tool is unsupported.'
    )
  }
  return undefined
}
