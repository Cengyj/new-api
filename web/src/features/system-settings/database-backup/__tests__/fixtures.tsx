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
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import { act, render } from '@testing-library/react'
import type { ReactNode } from 'react'
import { vi } from 'vitest'

import type {
  BackupConfig,
  BackupManifest,
  BackupStatus,
  BackupTask,
} from '../types'

export const config: BackupConfig = {
  enabled: false,
  account_id: 'a'.repeat(32),
  bucket: 'existing-bucket',
  access_key_id: 'key-id',
  secret_configured: true,
  jurisdiction: '',
  prefix: 'new-api/deployment',
  capacity_bytes: 10737418240,
  daily_limit: 4,
  retention_days: null,
  schedule_enabled: false,
  interval_seconds: 21600,
  timezone: 'Asia/Shanghai',
  revision: 1,
}

export const manifest: BackupManifest = {
  id: 'backup-one',
  deployment_id: 'deployment',
  engine: 'postgres',
  database_name: 'gateway',
  database_version: '18.1',
  tool_version: 'pg_dump 18.1',
  application_version: 'v1.0.0-rc.52-custom',
  archive_version: 1,
  archive_format: 'pg-custom',
  snapshot_at: 1796108400,
  uploaded_at: 1796108500,
  verified_at: 1796108510,
  size: 2048,
  sha256: 'a'.repeat(64),
}

export const task: BackupTask = {
  task_id: 'task-one',
  type: 'database_backup',
  status: 'running',
  phase: 'exporting',
  progress: 20,
  backup_id: 'backup-one',
  created_at: 1796108400,
  updated_at: 1796108410,
  error: '',
  result: '',
}

export const status: BackupStatus = {
  config,
  database: {
    engine: 'postgres',
    name: 'gateway',
    version: '18.1',
    version_number: 180001,
    tool_version: 'pg_dump 18.1',
    tool_path: '/usr/bin/pg_dump',
    fingerprint: 'target-1',
    supported: true,
    reason: '',
    separate_log_database: true,
  },
  backups: [],
  tasks: [],
  clearable_task_ids: [],
  local: null,
  cleanup: {
    last_run_at: 0,
    deleted_count: 0,
    freed_bytes: 0,
    error: '',
    next_run_at: 0,
  },
  used_bytes: 0,
  metadata_bytes: 0,
  capacity_known: false,
  bucket_used_bytes: 0,
  bucket_usage_known: false,
  bucket_usage_checked_at: 0,
  bucket_usage_error: '',
  daily_used: 0,
  next_backup_at: 0,
  executor: 'backup-node',
  restore_available: true,
  restore_reason: '',
  error: '',
}

export async function renderBackupView(content: ReactNode) {
  vi.spyOn(window, 'scrollTo').mockImplementation(() => undefined)
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  const root = createRootRoute({ component: () => content })
  const router = createRouter({
    routeTree: root,
    history: createMemoryHistory({ initialEntries: ['/'] }),
  })
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  )
  await act(() => router.load())
  return client
}
