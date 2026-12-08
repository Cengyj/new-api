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
export type BackupConfig = {
  enabled: boolean
  account_id: string
  bucket: string
  access_key_id: string
  secret_configured: boolean
  jurisdiction: '' | 'eu' | 'us' | 'fedramp'
  prefix: string
  capacity_bytes: number
  daily_limit: number
  retention_days: number | null
  schedule_enabled: boolean
  interval_seconds: number
  timezone: string
  revision: number
}

export type BackupConfigInput = Omit<BackupConfig, 'secret_configured'> & {
  secret_access_key: string
}

export type BackupConnectionInput = Pick<
  BackupConfigInput,
  | 'account_id'
  | 'jurisdiction'
  | 'access_key_id'
  | 'secret_access_key'
  | 'revision'
  | 'bucket'
  | 'prefix'
>

export type BackupDatabase = {
  engine: string
  name: string
  version: string
  version_number: number
  tool_version: string
  tool_path: string
  fingerprint: string
  supported: boolean
  reason: string
  separate_log_database: boolean
}

export type BackupManifest = {
  id: string
  deployment_id: string
  engine: string
  database_name: string
  database_version: string
  tool_version: string
  application_version: string
  archive_version: number
  archive_format: string
  snapshot_at: number
  uploaded_at: number
  verified_at: number
  size: number
  sha256: string
}

export type DatabaseBackup = BackupManifest & {
  actual_size?: number
  restorable: boolean
  reason: string
  expires_at: number | null
}

export type BackupTask = {
  task_id: string
  type: string
  status: 'pending' | 'running' | 'succeeded' | 'failed'
  phase: string
  progress: number
  backup_id: string
  preflight_id?: string
  created_at: number
  updated_at: number
  error: string
  error_message?: { key: string; params?: Record<string, unknown> }
  result: string
}

export type BackupLocalCopy = BackupManifest & {
  path: string
  valid: boolean
  error: string
}

export type BackupCleanup = {
  last_run_at: number
  deleted_count: number
  freed_bytes: number
  error: string
  next_run_at: number
}

export type BackupStatus = {
  config: BackupConfig
  database: BackupDatabase
  backups: DatabaseBackup[]
  tasks: BackupTask[]
  clearable_task_ids: string[]
  local: BackupLocalCopy | null
  local_error?: string
  cleanup: BackupCleanup
  used_bytes: number
  metadata_bytes: number
  capacity_known: boolean
  bucket_used_bytes: number
  bucket_usage_known: boolean
  bucket_usage_checked_at: number
  bucket_usage_error: string
  bucket_usage_error_message?: { key: string; params?: Record<string, unknown> }
  daily_used: number
  daily_reserved?: number
  next_backup_at: number
  executor: string
  restore_available: boolean
  restore_reason: string
  restore_reason_message?: { key: string; params?: Record<string, unknown> }
  error: string
}

export type RestorePreflight = {
  preflight_id: string
  backup_id: string
  target_fingerprint: string
  target_name: string
  manifest: BackupManifest
  expires_at: number
}

export type PreflightResult =
  | RestorePreflight
  | { task: BackupTask; preflight?: RestorePreflight }
