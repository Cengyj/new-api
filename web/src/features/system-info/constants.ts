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
// Maps backend system task type constants to i18n source keys. Unknown/future
// types fall back to their raw identifier so the panel never shows blank.
export const SYSTEM_TASK_TYPE_LABEL: Record<string, string> = {
  database_backup: 'Database backup',
  database_restore: 'Database restore',
  database_cleanup: 'Backup expiration cleanup',
  database_inventory: 'Backup inventory refresh',
  database_restore_preflight: 'Restore preflight',
  database_local_repair: 'Local backup repair',
  database_local_reupload: 'Local backup re-upload',
  log_cleanup: 'Log cleanup',
  channel_test: 'Batch channel test',
  channel_balance: 'Batch balance update',
  model_update: 'Batch upstream model update',
  midjourney_poll: 'Drawing task polling',
  async_task_poll: 'Async task polling',
  system_task_cleanup: 'Task history cleanup',
  sync_options: 'Settings sync',
  sync_channels: 'Channel sync',
  sync_authz: 'Permission sync',
  sync_plugins: 'Plugin sync',
  sync_oauth_providers: 'Login provider sync',
  sync_models: 'Model sync',
  sync_subscription_plans: 'Subscription plan sync',
}

export const DATABASE_BACKUP_PHASE_LABEL: Record<string, string> = {
  queued: 'Queued',
  preflight: 'Checking backup requirements',
  exporting: 'Exporting a consistent snapshot',
  capacity: 'Checking R2 capacity',
  uploading: 'Uploading backup',
  verifying: 'Verifying remote content',
  local_copy: 'Updating the local copy',
  listing: 'Discovering backups',
  cleaning: 'Removing expired backups',
  downloading: 'Downloading and verifying backup',
  awaiting_confirmation: 'Ready for restore confirmation',
  draining: 'Waiting for database writes to finish',
  rollback_point: 'Creating the rollback point',
  restoring: 'Restoring the database',
  validating: 'Validating restored data',
  refreshing: 'Refreshing connections and caches',
  committed: 'Restore committed',
  rollback_committed: 'Database rolled back; some nodes are waiting to resume',
  aborting: 'Restore precheck failed; some nodes remain paused',
  rolling_back: 'Rolling back the interrupted restore',
  completed: 'Completed',
  failed: 'Failed',
}
