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
import { focusManager } from '@tanstack/react-query'
import {
  act,
  cleanup,
  render,
  screen,
  waitFor,
  within,
} from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { AxiosAdapter } from 'axios'
import i18next from 'i18next'
import { toast } from 'sonner'
import { afterEach, beforeAll, beforeEach, expect, it, vi } from 'vitest'

import { SidebarInset } from '@/components/ui/sidebar'
import zhLocale from '@/i18n/locales/zh.json'
import { api } from '@/lib/api'
import { formatBytes, formatNumber, formatTimestampToDate } from '@/lib/format'
import { ROLE } from '@/lib/roles'
import { useAuthStore } from '@/stores/auth-store'

import { getBackupStatus, getRestorePreflight } from '../api'
import { BackupHistory } from '../backup-history'
import { DatabaseBackupPage } from '../index'
import { BackupStatusOverview } from '../status-overview'
import { BackupTaskProgress } from '../task-progress'
import { config, manifest, renderBackupView, status, task } from './fixtures'

beforeAll(async () => {
  await i18next.init({
    lng: 'en',
    fallbackLng: 'en',
    keySeparator: false,
    nsSeparator: false,
    interpolation: { escapeValue: false },
    resources: { en: { translation: {} } },
  })
})

beforeEach(() => {
  useAuthStore
    .getState()
    .auth.setUser({ id: 1, username: 'root', role: ROLE.SUPER_ADMIN })
})

afterEach(async () => {
  cleanup()
  useAuthStore.getState().auth.reset()
  focusManager.setFocused(undefined)
  vi.useRealTimers()
  await i18next.changeLanguage('en')
  vi.restoreAllMocks()
})

it('keeps the main database and tools visible with a single four-metric summary band', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: {
        ...status,
        next_backup_at: manifest.snapshot_at + 21600,
        config: {
          ...config,
          enabled: true,
          schedule_enabled: true,
          retention_days: 7,
        },
      },
    },
  })
  const client = await renderBackupView(<DatabaseBackupPage />)
  expect(
    await screen.findByRole('heading', {
      name: 'Current main database',
      level: 3,
    })
  ).toHaveClass('text-xs')
  expect(screen.getByText('postgres 18.1')).toBeVisible()
  expect(screen.getByText('gateway')).toBeVisible()
  const databaseHeader = screen.getByRole('button', { name: 'Back up now' })
    .parentElement?.parentElement
  expect(databaseHeader).toHaveClass('flex', 'flex-col', 'sm:flex-row')
  expect(databaseHeader).toContainElement(screen.getByText('gateway'))
  const metrics = screen
    .getByText('R2 bucket usage')
    .closest('dl') as HTMLElement
  expect(metrics).toHaveClass(
    'grid',
    'grid-cols-2',
    'xl:grid-cols-4',
    'bg-muted/20',
    'rounded-xl',
    'border'
  )
  expect(within(metrics).getAllByRole('term')).toHaveLength(4)
  for (const metric of within(metrics).getAllByRole('term')) {
    expect(metric.parentElement).toHaveClass('min-w-0')
    expect(metric.parentElement).not.toHaveClass('rounded-xl')
    expect(metric.parentElement).not.toHaveClass('border')
  }
  expect(within(metrics).getByText('Deployment backups / limit')).toBeVisible()
  expect(within(metrics).getByText('Uploaded today / limit')).toBeVisible()
  expect(within(metrics).getByText('Next backup')).toBeVisible()
  expect(
    within(metrics).getByText(
      formatTimestampToDate(manifest.snapshot_at + 21600)
    )
  ).toBeVisible()
  expect(screen.getByText('Quota settlement: Asia/Shanghai')).toBeVisible()
  expect(screen.getByText('Retention limit: 7 days')).toBeVisible()

  expect(
    screen.queryByRole('button', { name: /Backup details/ })
  ).not.toBeInTheDocument()
  expect(screen.queryByText('Backup details')).not.toBeInTheDocument()
  expect(screen.getByText('pg_dump 18.1')).toBeVisible()
  expect(screen.getByText('/usr/bin/pg_dump')).toBeVisible()
  expect(screen.getByText('backup-node')).toBeVisible()
  expect(screen.getByText('No local backup copy is available.')).toBeVisible()
  expect(screen.getByText('Last cleanup')).toBeVisible()
  client.clear()
})

it('keeps the overview outside ordered history, logs and settings tabs and defaults to history', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: { success: true, data: status },
  })
  const client = await renderBackupView(<DatabaseBackupPage />)
  const database = await screen.findByRole('heading', {
    name: 'Current main database',
  })
  const history = screen.getByRole('region', { name: 'Cloud backup history' })
  const historyTab = screen.getByRole('tab', { name: /^Cloud backup history/ })
  const logsTab = screen.getByRole('tab', { name: /^Backup logs/ })
  const settingsTab = screen.getByRole('tab', { name: /^Backup settings/ })
  const tabs = screen.getByRole('tablist')
  expect(within(tabs).getAllByRole('tab')).toEqual([
    historyTab,
    logsTab,
    settingsTab,
  ])
  expect(historyTab).toHaveAttribute('aria-selected', 'true')
  expect(logsTab).toHaveAttribute('aria-selected', 'false')
  expect(settingsTab).toHaveAttribute('aria-selected', 'false')
  const historyPanel = screen.getByRole('tabpanel', {
    name: /^Cloud backup history/,
  })
  expect(historyPanel).toContainElement(history)
  const cloudRefresh = screen.getByRole('button', {
    name: 'Refresh cloud inventory',
  })
  expect(cloudRefresh).toBeEnabled()
  expect(tabs.parentElement).toContainElement(cloudRefresh)
  expect(historyPanel).not.toContainElement(cloudRefresh)
  expect(tabs.compareDocumentPosition(cloudRefresh)).toBe(
    Node.DOCUMENT_POSITION_FOLLOWING
  )
  expect(cloudRefresh.parentElement).toHaveClass('ml-auto')
  expect(
    screen.queryByText(/Times are shown in your browser’s time zone:/)
  ).not.toBeInTheDocument()
  const progress = screen.getByLabelText('Backup task progress')
  expect(historyPanel).not.toContainElement(progress)
  expect(progress).not.toBeVisible()
  const metrics = screen
    .getByText('R2 bucket usage')
    .closest('dl') as HTMLElement
  expect(database.compareDocumentPosition(metrics)).toBe(
    Node.DOCUMENT_POSITION_FOLLOWING
  )
  const detailSections = [
    screen.getByRole('region', { name: 'Local backup copy' }),
    screen.getByRole('region', { name: 'Expiration cleanup' }),
    screen.getByRole('region', { name: 'Backup client tool' }),
  ]
  for (const overview of [database, metrics, ...detailSections]) {
    expect(overview).toBeVisible()
    expect(overview.closest('[role="tabpanel"]')).toBeNull()
    expect(overview.compareDocumentPosition(tabs)).toBe(
      Node.DOCUMENT_POSITION_FOLLOWING
    )
  }
  expect(
    screen.queryByRole('navigation', { name: 'Page' })
  ).not.toBeInTheDocument()
  expect(
    screen.queryByRole('button', { name: 'Refresh status' })
  ).not.toBeInTheDocument()
  const interval = screen.getByLabelText('Backup interval (hours)')
  expect(interval).not.toBeVisible()

  await userEvent.click(logsTab)
  const logsPanel = screen.getByRole('tabpanel', { name: /^Backup logs/ })
  expect(logsPanel).toContainElement(progress)
  expect(logsPanel).not.toContainElement(history)
  expect(historyPanel).not.toBeVisible()
  expect(history).not.toBeVisible()
  expect(progress).toBeVisible()
  expect(
    within(logsPanel).queryByRole('heading', { name: 'Task History' })
  ).not.toBeInTheDocument()
  expect(screen.getByText('No backup tasks yet.')).toBeVisible()
  const refresh = screen.getByRole('button', { name: 'Refresh status' })
  expect(tabs.parentElement).toContainElement(refresh)
  expect(logsPanel).not.toContainElement(refresh)
  expect(refresh).toBeEnabled()
  expect(
    screen.queryByRole('button', { name: 'Refresh cloud inventory' })
  ).not.toBeInTheDocument()
  expect(screen.getByRole('navigation', { name: 'Page' })).toBeVisible()

  await userEvent.click(settingsTab)
  expect(
    screen.getByRole('tabpanel', { name: /^Backup settings/ })
  ).toBeVisible()
  expect(interval).toBeVisible()
  expect(history).not.toBeVisible()
  expect(progress).not.toBeVisible()
  for (const overview of [database, metrics, ...detailSections]) {
    expect(overview).toBeVisible()
  }
  expect(
    screen.queryByRole('navigation', { name: 'Page' })
  ).not.toBeInTheDocument()
  expect(
    screen.queryByRole('button', { name: 'Refresh status' })
  ).not.toBeInTheDocument()
  expect(
    screen.queryByRole('button', { name: 'Refresh cloud inventory' })
  ).not.toBeInTheDocument()
  expect(
    screen.queryByRole('button', {
      name: /^(?:Cloud backup history|Backup (?:logs|settings))/,
    })
  ).not.toBeInTheDocument()

  await userEvent.click(historyTab)
  expect(history).toBeVisible()
  expect(progress).not.toBeVisible()
  expect(interval).not.toBeVisible()
  expect(
    screen.getByRole('button', { name: 'Refresh cloud inventory' })
  ).toBeEnabled()
  expect(
    screen.queryByRole('button', { name: 'Refresh status' })
  ).not.toBeInTheDocument()
  expect(
    screen.queryByRole('navigation', { name: 'Page' })
  ).not.toBeInTheDocument()
  client.clear()
})

it('keeps local backup actions beside the title above snapshot details and copies the complete unframed path', async () => {
  const path =
    '/data/backups/new-api-production-primary-database/snapshots/2026-12-03/backup-4cb4e175a2d340079969b37f56315abd-postgresql-18.dump'
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: {
        ...status,
        local: { ...manifest, path, valid: true, error: '' },
      },
    },
  })
  const user = userEvent.setup()
  const writeText = vi
    .spyOn(navigator.clipboard, 'writeText')
    .mockResolvedValue()
  const client = await renderBackupView(<DatabaseBackupPage />)
  const local = await screen.findByRole('region', { name: 'Local backup copy' })
  const header = local.firstElementChild as HTMLElement
  expect(header).toHaveClass(
    'flex',
    'flex-wrap',
    'items-center',
    'justify-between'
  )
  const heading = within(header).getByRole('heading', {
    name: 'Local backup copy',
  })
  expect(heading).toBeVisible()
  const verified = within(header).getByText('Verified')
  expect(verified).toBeVisible()
  expect(heading.parentElement).toHaveClass('flex', 'flex-wrap')
  expect(heading.parentElement).toContainElement(verified)
  const snapshot = within(local).getByText(
    `${formatTimestampToDate(manifest.snapshot_at)} · ${formatBytes(manifest.size)}`
  )
  expect(snapshot).toBeVisible()
  expect(header).not.toContainElement(snapshot)
  const repair = within(header).getByRole('button', {
    name: 'Verify or repair local copy',
  })
  const reupload = within(header).getByRole('button', {
    name: 'Re-upload local backup',
  })
  expect(repair).toBeEnabled()
  expect(reupload).toBeEnabled()
  const actions = repair.parentElement as HTMLElement
  expect(actions).toHaveClass('ml-auto', 'flex', 'flex-wrap', 'justify-end')
  expect(within(actions).getAllByRole('button')).toEqual([repair, reupload])

  const visiblePath = within(local).getByText(path)
  expect(visiblePath).toBeVisible()
  expect(visiblePath).toHaveClass('min-w-0', 'break-all')
  expect(visiblePath).not.toHaveClass('truncate')
  const pathContainer = visiblePath.parentElement as HTMLElement
  expect(pathContainer).not.toHaveClass('bg-muted/35')
  expect(
    within(local).queryByText(
      'The local copy is stored on the executor’s persistent volume. Re-upload keeps its original snapshot time.'
    )
  ).not.toBeInTheDocument()
  for (const [before, after] of [
    [heading, repair],
    [reupload, snapshot],
    [header, snapshot],
    [snapshot, pathContainer],
  ]) {
    expect(before.compareDocumentPosition(after)).toBe(
      Node.DOCUMENT_POSITION_FOLLOWING
    )
  }
  await user.click(
    within(pathContainer).getByRole('button', {
      name: 'Copy local backup path',
    })
  )
  await waitFor(() => expect(writeText).toHaveBeenCalledExactlyOnceWith(path))
  expect(
    await within(pathContainer).findByRole('button', { name: 'Copied' })
  ).toBeVisible()
  client.clear()
})

it('keeps local, cleanup and tool information above the tabs without the main-database scope sentence', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: {
        ...status,
        metadata_bytes: 1024,
        cleanup: {
          ...status.cleanup,
          last_run_at: 100,
          next_run_at: 200,
          deleted_count: 2,
          freed_bytes: 4096,
        },
      },
    },
  })
  const client = await renderBackupView(<DatabaseBackupPage />)
  const cleanupSection = await screen.findByRole('region', {
    name: 'Expiration cleanup',
  })
  const detailColumns = cleanupSection.parentElement as HTMLElement
  expect(detailColumns.parentElement).toHaveClass('@container/backup-details')
  expect(detailColumns).toHaveClass(
    'grid',
    'min-w-0',
    'gap-5',
    '@min-[54rem]/backup-details:grid-cols-[minmax(0,2fr)_minmax(0,1fr)_minmax(0,1fr)]',
    '@min-[88rem]/backup-details:grid-cols-[minmax(0,48rem)_minmax(0,1fr)_minmax(0,1fr)]'
  )
  expect(cleanupSection).toHaveClass(
    'border-t',
    '@min-[54rem]/backup-details:border-t-0',
    '@min-[54rem]/backup-details:border-l'
  )
  const local = screen.getByRole('region', { name: 'Local backup copy' })
  const tools = screen.getByRole('region', { name: 'Backup client tool' })
  expect(local.parentElement).toBe(detailColumns)
  expect(tools.parentElement).toBe(detailColumns)
  for (const section of [local, cleanupSection, tools]) {
    expect(section).toHaveClass('gap-3')
  }
  expect(tools).toHaveClass(
    'border-t',
    '@min-[54rem]/backup-details:border-t-0',
    '@min-[54rem]/backup-details:border-l'
  )
  expect(tools.className).not.toMatch(/col-span-|grid-cols-/)
  expect(within(detailColumns).getAllByRole('region')).toEqual([
    local,
    cleanupSection,
    tools,
  ])
  expect(local).toBeVisible()
  expect(cleanupSection).toBeVisible()
  expect(tools).toBeVisible()
  expect(
    within(tools).getByRole('heading', { name: 'Backup client tool' })
  ).toBeVisible()
  expect(
    screen.queryByRole('button', { name: /Backup details/ })
  ).not.toBeInTheDocument()
  expect(within(cleanupSection).getAllByRole('term')).toHaveLength(4)
  expect(within(cleanupSection).getAllByRole('definition')).toHaveLength(4)
  const cleanupMetrics = within(cleanupSection)
    .getByText('Last cleanup')
    .closest('dl')
  expect(cleanupMetrics).toHaveClass('grid', 'grid-cols-2')
  expect(cleanupMetrics).not.toHaveClass('@min-[36rem]/cleanup:grid-cols-4')
  for (const [label, value] of [
    ['Last cleanup', formatTimestampToDate(100)],
    ['Next cleanup', formatTimestampToDate(200)],
    ['Backups deleted', '2'],
    ['Space released', formatBytes(4096)],
  ]) {
    const metric = within(cleanupSection).getByText(label)
      .parentElement as HTMLElement
    expect(within(metric).getByRole('definition')).toHaveTextContent(value)
    expect(within(metric).getByText(value)).toBeVisible()
    expect(metric).toHaveClass('flex', 'min-w-0', 'flex-col')
  }
  const toolVersion = within(tools).getByText('pg_dump 18.1')
  const toolPath = within(tools).getByText('/usr/bin/pg_dump')
  expect(toolVersion).toBeVisible()
  expect(toolPath).toBeVisible()
  const executor = within(tools).getByText('Executor')
    .parentElement as HTMLElement
  expect(within(executor).getByRole('definition')).toHaveTextContent(
    'backup-node'
  )
  const manifestStorage = within(tools).getByText(
    `Manifest storage: ${formatBytes(1024)}`
  )
  expect(manifestStorage).toBeVisible()
  expect(
    within(tools).getByText(
      /The separately configured log database is excluded\./
    )
  ).toBeVisible()
  expect(
    screen.queryByText(
      /Backups include the current main database and its colocated log tables\./
    )
  ).not.toBeInTheDocument()
  const toolIdentity = toolVersion.parentElement
  expect(toolIdentity).toContainElement(toolPath)
  const toolContent = toolIdentity?.parentElement
  expect(toolContent).toHaveClass(
    'flex',
    'flex-wrap',
    'gap-y-3',
    '@min-[54rem]/backup-details:flex-col',
    '@min-[54rem]/backup-details:items-start'
  )
  expect([...(toolContent?.children ?? [])]).toEqual([
    toolIdentity,
    executor.closest('dl'),
    manifestStorage,
  ])
  expect(toolPath.compareDocumentPosition(executor)).toBe(
    Node.DOCUMENT_POSITION_FOLLOWING
  )
  expect(
    detailColumns.compareDocumentPosition(screen.getByRole('tablist'))
  ).toBe(Node.DOCUMENT_POSITION_FOLLOWING)
  await userEvent.click(screen.getByRole('tab', { name: /^Backup settings/ }))
  expect(local).toBeVisible()
  expect(cleanupSection).toBeVisible()
  expect(tools).toBeVisible()
  expect(local.closest('[role="tabpanel"]')).toBeNull()
  expect(cleanupSection.closest('[role="tabpanel"]')).toBeNull()
  expect(tools.closest('[role="tabpanel"]')).toBeNull()
  client.clear()
})

it('separates whole-bucket storage from the deployment capacity and retains GiB limits', () => {
  render(
    <BackupStatusOverview
      status={{
        ...status,
        bucket_used_bytes: 40 * 1024 ** 3,
        bucket_usage_known: true,
        bucket_usage_checked_at: manifest.uploaded_at,
        bucket_usage_error: '',
        capacity_known: true,
        used_bytes: 2 * 1024 ** 3,
      }}
      busy={false}
      onAction={vi.fn()}
    />
  )
  const bucket = screen.getByText('R2 bucket usage')
    .parentElement as HTMLElement
  expect(within(bucket).getByText('42.9 GB')).toBeVisible()
  expect(
    within(bucket).getByText(
      `Last updated: ${formatTimestampToDate(manifest.uploaded_at)}`
    )
  ).toBeVisible()
  const deployment = screen.getByText('Deployment backups / limit')
    .parentElement as HTMLElement
  expect(deployment).toHaveTextContent('2.1 GB / 10 GiB')
  expect(within(deployment).getByRole('progressbar')).toHaveAttribute(
    'aria-valuenow',
    '20'
  )
  expect(within(bucket).queryByRole('progressbar')).not.toBeInTheDocument()
  expect(screen.getByRole('button', { name: 'Back up now' })).toBeEnabled()
})

it.each([
  ['unknown', false, 'Unknown'],
  ['known empty', true, '0 B'],
] as const)(
  'displays %s bucket usage independently of deployment usage',
  (_label, known, expected) => {
    render(
      <BackupStatusOverview
        status={{
          ...status,
          bucket_used_bytes: 0,
          bucket_usage_known: known,
          bucket_usage_checked_at: 0,
          bucket_usage_error: '',
          capacity_known: true,
          used_bytes: 4096,
        }}
        busy={false}
        onAction={vi.fn()}
      />
    )
    const bucket = screen.getByText('R2 bucket usage', { selector: 'dt' })
      .parentElement as HTMLElement
    expect(within(bucket).getByText(expected)).toBeVisible()
    expect(within(bucket).queryByText(/Last updated:/)).not.toBeInTheDocument()
    expect(
      screen.getByText('Deployment backups / limit').parentElement
    ).toHaveTextContent('4.1 KB / 10 GiB')
  }
)

it.each([
  [1, '0.000000001 GiB', '0,000000001 GiB'],
  [1048576, '0.000976563 GiB', '0,000976563 GiB'],
] as const)(
  'keeps a %i-byte capacity nonzero in GiB across language changes',
  async (bytes, english, french) => {
    render(
      <BackupStatusOverview
        status={{ ...status, config: { ...config, capacity_bytes: bytes } }}
        busy={false}
        onAction={vi.fn()}
      />
    )
    const deployment = screen.getByText(
      'Deployment backups / limit'
    ).parentElement
    expect(deployment).toHaveTextContent(english)
    await act(() => i18next.changeLanguage('fr'))
    expect(deployment).toHaveTextContent(french)
  }
)

it.each([
  [undefined, 'R2 bucket usage could not be determined'],
  [
    {
      key: 'R2 {{operation}} failed (HTTP {{status}}, code {{code}})',
      params: { operation: 'ListObjectsV2', status: 403, code: 'AccessDenied' },
    },
    'R2 ListObjectsV2 failed (HTTP 403, code AccessDenied)',
  ],
] as const)(
  'shows a bucket statistics failure %j without blocking explicit backup or history refresh',
  async (errorMessage, errorText) => {
    vi.spyOn(api, 'get').mockResolvedValue({
      data: {
        success: true,
        data: {
          ...status,
          bucket_used_bytes: 0,
          bucket_usage_known: false,
          bucket_usage_checked_at: 0,
          bucket_usage_error: 'R2 bucket usage could not be determined',
          bucket_usage_error_message: errorMessage,
        },
      },
    })
    const post = vi
      .spyOn(api, 'post')
      .mockResolvedValue({ data: { success: true, data: task } })
    const client = await renderBackupView(<DatabaseBackupPage />)
    const backup = await screen.findByRole('button', { name: 'Back up now' })
    const bucket = screen.getByText('R2 bucket usage', { selector: 'dt' })
      .parentElement as HTMLElement
    expect(within(bucket).getByText('Unknown')).toBeVisible()
    const error = screen.getByRole('alert')
    expect(error).toHaveTextContent(errorText)
    expect(error).toBeVisible()
    expect(bucket.closest('dl')).not.toContainElement(error)
    expect(backup).toBeEnabled()
    expect(
      screen.getByRole('button', { name: 'Refresh cloud inventory' })
    ).toBeEnabled()
    expect(post).not.toHaveBeenCalled()
    await userEvent.click(
      screen.getByRole('button', { name: 'Refresh cloud inventory' })
    )
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/api/database-backup/refresh', {})
    )
    await waitFor(() => expect(backup).toBeEnabled())
    await userEvent.click(backup)
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/api/database-backup/backup', {})
    )
    client.clear()
  }
)

it.each([
  ['Back up now', 'backup'],
  ['Refresh cloud inventory', 'refresh'],
])(
  'runs %s only on request while automatic backups remain disabled',
  async (label, action) => {
    const get = vi
      .spyOn(api, 'get')
      .mockResolvedValue({ data: { success: true, data: status } })
    const post = vi
      .spyOn(api, 'post')
      .mockResolvedValue({ data: { success: true, data: task } })
    const put = vi.spyOn(api, 'put')
    const client = await renderBackupView(<DatabaseBackupPage />)
    expect(
      await screen.findByRole('button', { name: 'Back up now' })
    ).toBeEnabled()
    expect(
      screen.getByRole('button', { name: 'Refresh cloud inventory' })
    ).toBeEnabled()
    expect(
      screen.getByText('Save the R2 connection, then refresh to find backups.')
    ).toBeVisible()
    expect(
      screen.getByRole('tab', { name: /^Cloud backup history/ })
    ).toHaveAttribute('aria-selected', 'true')
    expect(get).toHaveBeenCalledWith(
      '/api/database-backup/status',
      expect.anything()
    )
    expect(post).not.toHaveBeenCalled()
    await userEvent.click(screen.getByRole('button', { name: label }))
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith(`/api/database-backup/${action}`, {})
    )
    expect(post).toHaveBeenCalledTimes(1)
    expect(put).not.toHaveBeenCalled()
    expect(
      screen.getByRole('switch', { name: 'Enable R2 backups' })
    ).not.toBeChecked()
    client.clear()
  }
)

it.each([
  ['account', { account_id: '' }],
  ['bucket', { bucket: '' }],
  ['prefix', { prefix: '' }],
  ['access key', { access_key_id: '' }],
  ['secret', { secret_configured: false }],
] as const)(
  'disables manual backup actions when the saved %s is missing',
  async (_field, missing) => {
    vi.spyOn(api, 'get').mockResolvedValue({
      data: {
        success: true,
        data: {
          ...status,
          config: { ...config, ...missing },
          local: {
            ...manifest,
            path: '/data/backups/latest.dump',
            valid: true,
            error: '',
          },
        },
      },
    })
    const client = await renderBackupView(<DatabaseBackupPage />)
    expect(
      await screen.findByRole('button', { name: 'Back up now' })
    ).toBeDisabled()
    expect(
      screen.getByRole('tab', { name: /^Backup settings/ })
    ).toHaveAttribute('aria-selected', 'true')
    expect(
      screen.getByRole('button', { name: 'Back up now' })
    ).toHaveAccessibleDescription('Complete the R2 connection settings.')
    expect(screen.getByLabelText('R2 Account ID')).toBeVisible()
    expect(
      screen.queryByRole('region', { name: 'Cloud backup history' })
    ).not.toBeInTheDocument()
    await userEvent.click(
      screen.getByRole('tab', { name: /^Cloud backup history/ })
    )
    const history = screen.getByRole('region', { name: 'Cloud backup history' })
    expect(history).toBeVisible()
    expect(
      screen.getByRole('tabpanel', { name: /^Cloud backup history/ })
    ).toContainElement(history)
    expect(
      screen.getByRole('button', { name: 'Refresh cloud inventory' })
    ).toBeDisabled()
    expect(
      screen.getByRole('region', { name: 'Local backup copy' })
    ).toBeVisible()
    expect(
      screen.getByRole('region', { name: 'Expiration cleanup' })
    ).toBeVisible()
    expect(
      screen.getByRole('button', { name: 'Verify or repair local copy' })
    ).toBeDisabled()
    expect(
      screen.getByRole('button', { name: 'Re-upload local backup' })
    ).toBeDisabled()
    client.clear()
  }
)

it.each([
  [
    'database unsupported',
    { database: { ...status.database, supported: false } },
    false,
  ],
  ['daily quota exhausted', { daily_used: config.daily_limit }, true],
  [
    'upload capacity unconfigured',
    { config: { ...config, capacity_bytes: 0 } },
    false,
  ],
  [
    'upload daily limit unconfigured',
    { config: { ...config, daily_limit: 0 } },
    false,
  ],
  [
    'upload capacity fractional',
    { config: { ...config, capacity_bytes: 1024.5 } },
    false,
  ],
  [
    'upload daily limit fractional',
    { config: { ...config, daily_limit: 1.5 } },
    false,
  ],
] as const)(
  'allows repair and history refresh but applies upload requirements when %s',
  async (_reason, overrides, canReupload) => {
    vi.spyOn(api, 'get').mockResolvedValue({
      data: {
        success: true,
        data: {
          ...status,
          local: {
            ...manifest,
            path: '/data/backups/latest.dump',
            valid: true,
            error: '',
          },
          ...overrides,
        },
      },
    })
    const client = await renderBackupView(<DatabaseBackupPage />)
    expect(
      await screen.findByRole('button', { name: 'Back up now' })
    ).toBeDisabled()
    await userEvent.click(
      screen.getByRole('tab', { name: /^Cloud backup history/ })
    )
    expect(
      screen.getByRole('button', { name: 'Refresh cloud inventory' })
    ).toBeEnabled()
    expect(
      screen.getByRole('button', { name: 'Verify or repair local copy' })
    ).toBeEnabled()
    const reupload = screen.getByRole('button', {
      name: 'Re-upload local backup',
    })
    if (canReupload) {
      expect(reupload).toBeEnabled()
    } else {
      expect(reupload).toBeDisabled()
    }
    client.clear()
  }
)

it('disables manual backup actions while a persisted task is active', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: {
        ...status,
        local: {
          ...manifest,
          path: '/data/backups/latest.dump',
          valid: true,
          error: '',
        },
        tasks: [
          {
            ...task,
            task_id: 'latest-complete',
            status: 'succeeded',
            phase: 'completed',
          },
          task,
        ],
      },
    },
  })
  const client = await renderBackupView(<DatabaseBackupPage />)
  expect(
    await screen.findByRole('button', { name: 'Back up now' })
  ).toBeDisabled()
  expect(screen.getByRole('tab', { name: /^Backup logs/ })).toHaveAttribute(
    'aria-selected',
    'true'
  )
  await userEvent.click(
    screen.getByRole('tab', { name: /^Cloud backup history/ })
  )
  expect(
    screen.getByRole('button', { name: 'Refresh cloud inventory' })
  ).toBeDisabled()
  expect(
    screen.getByRole('button', { name: 'Verify or repair local copy' })
  ).toBeDisabled()
  expect(
    screen.getByRole('button', { name: 'Re-upload local backup' })
  ).toBeDisabled()
  client.clear()
})

it.each([
  ['Verify or repair local copy', 'local-repair'],
  ['Re-upload local backup', 'local-reupload'],
] as const)(
  'runs %s only on request while the master switch remains off',
  async (label, action) => {
    vi.spyOn(api, 'get').mockResolvedValue({
      data: {
        success: true,
        data: {
          ...status,
          local: {
            ...manifest,
            path: '/data/backups/latest.dump',
            valid: true,
            error: '',
          },
        },
      },
    })
    const post = vi
      .spyOn(api, 'post')
      .mockResolvedValue({ data: { success: true, data: task } })
    const put = vi.spyOn(api, 'put')
    const client = await renderBackupView(<DatabaseBackupPage />)
    const button = await screen.findByRole('button', { name: label })
    expect(button).toBeEnabled()
    expect(
      screen.getByRole('switch', { name: 'Enable R2 backups' })
    ).not.toBeChecked()
    expect(post).not.toHaveBeenCalled()
    await userEvent.click(button)
    await waitFor(() =>
      expect(post).toHaveBeenCalledExactlyOnceWith(
        `/api/database-backup/${action}`,
        {}
      )
    )
    expect(put).not.toHaveBeenCalled()
    expect(
      screen.getByRole('switch', { name: 'Enable R2 backups' })
    ).not.toBeChecked()
    client.clear()
  }
)

it('allows repair but blocks reupload of an invalid local copy', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: {
        ...status,
        local: {
          ...manifest,
          path: '/data/backups/latest.dump',
          valid: false,
          error: 'Backup checksum mismatch',
        },
      },
    },
  })
  const client = await renderBackupView(<DatabaseBackupPage />)
  expect(
    await screen.findByRole('button', { name: 'Verify or repair local copy' })
  ).toBeEnabled()
  expect(
    screen.getByRole('button', { name: 'Re-upload local backup' })
  ).toBeDisabled()
  client.clear()
})

it.each([
  ['no cloud backups', [], false],
  [
    'only an unusable cloud backup',
    [
      {
        ...manifest,
        restorable: false,
        reason: 'Backup checksum mismatch',
        expires_at: null,
      },
    ],
    false,
  ],
  [
    'a recoverable cloud backup',
    [{ ...manifest, restorable: true, reason: '', expires_at: null }],
    true,
  ],
] as const)(
  'requires a recoverable cloud backup to repair an absent local copy with %s',
  async (_case, backups, canRepair) => {
    vi.spyOn(api, 'get').mockResolvedValue({
      data: { success: true, data: { ...status, backups } },
    })
    const post = vi
      .spyOn(api, 'post')
      .mockResolvedValue({ data: { success: true, data: task } })
    const client = await renderBackupView(<DatabaseBackupPage />)
    const local = await screen.findByRole('region', {
      name: 'Local backup copy',
    })
    expect(
      within(local).getByText('No local backup copy is available.')
    ).toBeVisible()
    expect(
      within(local).queryByRole('button', { name: 'Re-upload local backup' })
    ).not.toBeInTheDocument()
    const repair = within(local).getByRole('button', {
      name: 'Verify or repair local copy',
    })
    if (canRepair) {
      expect(repair).toBeEnabled()
    } else {
      expect(repair).toBeDisabled()
    }
    expect(post).not.toHaveBeenCalled()
    await userEvent.click(repair)
    if (canRepair) {
      await waitFor(() =>
        expect(post).toHaveBeenCalledExactlyOnceWith(
          '/api/database-backup/local-repair',
          {}
        )
      )
    } else {
      expect(post).not.toHaveBeenCalled()
    }
    client.clear()
  }
)

it('starts only restore preflight with the master switch and saved schedule off and requires confirmation', async () => {
  const ready = {
    preflight_id: 'preflight-1',
    backup_id: manifest.id,
    target_fingerprint: 'target-1',
    target_name: 'gateway',
    manifest,
    expires_at: Math.floor(Date.now() / 1000) + 300,
  }
  vi.spyOn(api, 'get').mockImplementation(async (url) => ({
    data: {
      success: true,
      data:
        url === '/api/database-backup/status'
          ? {
              ...status,
              backups: [
                { ...manifest, restorable: true, reason: '', expires_at: null },
              ],
            }
          : ready,
    },
  }))
  const post = vi.spyOn(api, 'post').mockResolvedValue({
    data: { success: true, data: ready },
  })
  const put = vi.spyOn(api, 'put')
  const client = await renderBackupView(<DatabaseBackupPage />)
  const restore = await screen.findByRole('button', {
    name: 'Restore backup backup-one',
  })
  expect(restore).toBeEnabled()
  expect(
    screen.getByRole('switch', { name: 'Enable R2 backups' })
  ).not.toBeChecked()
  await userEvent.click(screen.getByRole('tab', { name: /^Backup settings/ }))
  expect(screen.getAllByRole('switch')).toHaveLength(1)
  expect(screen.getByLabelText('Backup interval (hours)')).toHaveValue('6')
  expect(post).not.toHaveBeenCalled()
  await userEvent.click(
    screen.getByRole('tab', { name: /^Cloud backup history/ })
  )
  await userEvent.click(restore)
  const dialog = await screen.findByRole('alertdialog', {
    name: 'Restore main database',
  })
  expect(within(dialog).getByText('gateway')).toBeVisible()
  expect(
    within(dialog).getByText(
      'Restoring overwrites main-database changes made after this snapshot.'
    )
  ).toBeVisible()
  expect(
    within(dialog).getByRole('button', { name: 'Verify identity and restore' })
  ).toBeEnabled()
  expect(post).toHaveBeenCalledExactlyOnceWith(
    '/api/database-backup/restore/preflight',
    { backup_id: manifest.id }
  )
  expect(put).not.toHaveBeenCalled()
  client.clear()
})

it('reopens a prepared restore confirmation with the master switch off without starting a restore', async () => {
  const prepared = {
    ...task,
    task_id: 'prepared-page-two',
    type: 'database_restore_preflight',
    status: 'succeeded',
    phase: 'awaiting_confirmation',
    result: 'Prepared restore on page two',
  }
  const tasks = [
    ...Array.from({ length: 10 }, (_, index) => ({
      ...task,
      task_id: `closed-preflight-${index + 1}`,
      type: 'database_restore_preflight',
      status: index === 0 ? 'failed' : 'succeeded',
      phase: index === 0 ? 'failed' : 'completed',
      result: `Closed preflight ${index + 1}`,
    })),
    prepared,
  ]
  const ready = {
    preflight_id: prepared.task_id,
    backup_id: manifest.id,
    target_fingerprint: 'target-1',
    target_name: 'gateway',
    manifest,
    expires_at: Math.floor(Date.now() / 1000) + 300,
  }
  const get = vi.spyOn(api, 'get').mockImplementation(async (url) => ({
    data: {
      success: true,
      data:
        url === '/api/database-backup/status' ? { ...status, tasks } : ready,
    },
  }))
  const post = vi.spyOn(api, 'post')
  const client = await renderBackupView(<DatabaseBackupPage />)
  expect(
    await screen.findByRole('tab', { name: /^Backup logs/ })
  ).toHaveAttribute('aria-selected', 'true')
  const progress = screen.getByLabelText('Backup task progress')
  expect(within(progress).getByText('Closed preflight 1')).toBeVisible()
  expect(within(progress).getByText('Closed preflight 10')).toBeVisible()
  expect(
    screen.queryByRole('button', { name: 'Review restore preflight' })
  ).not.toBeInTheDocument()
  await userEvent.click(screen.getByRole('button', { name: 'Go to next page' }))
  const table = within(progress).getByRole('table')
  expect(within(table).getAllByRole('columnheader').at(-1)).toBe(
    within(table).getByRole('columnheader', { name: 'Actions' })
  )
  const row = within(table).getByRole('row', {
    name: /Prepared restore on page two/,
  })
  const review = within(row).getByRole('button', {
    name: 'Review restore preflight',
  })
  expect(within(row).getAllByRole('cell').at(-1)).toContainElement(review)
  expect(
    screen.getAllByRole('button', { name: 'Review restore preflight' })
  ).toEqual([review])
  expect(review).toBeEnabled()
  await userEvent.click(review)
  const dialog = await screen.findByRole('alertdialog', {
    name: 'Restore main database',
  })
  expect(await within(dialog).findByText('gateway')).toBeVisible()
  expect(
    within(dialog).getByRole('button', { name: 'Verify identity and restore' })
  ).toBeEnabled()
  expect(
    get.mock.calls
      .map(([url]) => url)
      .filter((url) =>
        url.startsWith('/api/database-backup/restore/preflight/')
      )
  ).toEqual(['/api/database-backup/restore/preflight/prepared-page-two'])
  expect(post).not.toHaveBeenCalled()
  client.clear()
})

it.each([
  [
    'database is unsupported',
    { database: { ...status.database, supported: false } },
  ],
  ['coordinator is unavailable', { restore_available: false }],
  ['another task is active', { tasks: [task] }],
] as const)(
  'blocks restore and preflight review when the %s',
  async (_reason, overrides) => {
    vi.spyOn(api, 'get').mockResolvedValue({
      data: {
        success: true,
        data: {
          ...status,
          ...overrides,
          backups: [
            { ...manifest, restorable: true, reason: '', expires_at: null },
          ],
          tasks: [
            {
              ...task,
              task_id: 'prepared-restore',
              type: 'database_restore_preflight',
              status: 'succeeded',
              phase: 'awaiting_confirmation',
            },
            ...('tasks' in overrides ? overrides.tasks : []),
          ],
        },
      },
    })
    const post = vi.spyOn(api, 'post')
    const client = await renderBackupView(<DatabaseBackupPage />)
    await userEvent.click(
      await screen.findByRole('tab', { name: /^Cloud backup history/ })
    )
    expect(
      await screen.findByRole('button', { name: 'Restore backup backup-one' })
    ).toBeDisabled()
    await userEvent.click(screen.getByRole('tab', { name: /^Backup logs/ }))
    expect(
      screen.getByRole('button', { name: 'Review restore preflight' })
    ).toBeDisabled()
    expect(post).not.toHaveBeenCalled()
    client.clear()
  }
)

it.each([
  [
    'saved R2 connection is incomplete',
    { config: { ...config, secret_configured: false } },
  ],
  [
    'selected backup is damaged',
    {
      backups: [
        {
          ...manifest,
          restorable: false,
          reason: 'Backup checksum mismatch',
          expires_at: null,
        },
      ],
    },
  ],
] as const)(
  'blocks a new restore preflight when the %s',
  async (_reason, overrides) => {
    vi.spyOn(api, 'get').mockResolvedValue({
      data: {
        success: true,
        data: {
          ...status,
          backups: [
            { ...manifest, restorable: true, reason: '', expires_at: null },
          ],
          ...overrides,
        },
      },
    })
    const post = vi.spyOn(api, 'post')
    const client = await renderBackupView(<DatabaseBackupPage />)
    await userEvent.click(
      await screen.findByRole('tab', { name: /^Cloud backup history/ })
    )
    expect(
      await screen.findByRole('button', { name: 'Restore backup backup-one' })
    ).toBeDisabled()
    expect(post).not.toHaveBeenCalled()
    client.clear()
  }
)

it('shows empty history when a new executor returns null collections', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: {
        ...status,
        backups: null,
        tasks: null,
        clearable_task_ids: undefined,
      },
    },
  })
  const client = await renderBackupView(<DatabaseBackupPage />)
  expect(await screen.findByText('No cloud backups discovered')).toBeVisible()
  const tasks = screen.getByRole('tab', { name: /^Backup logs/ })
  expect(tasks).toHaveAttribute('aria-selected', 'false')
  expect(screen.getByText('No backup tasks yet.')).not.toBeVisible()
  await userEvent.click(tasks)
  expect(tasks).toHaveAttribute('aria-selected', 'true')
  expect(screen.getByText('No backup tasks yet.')).toBeVisible()
  expect(
    screen.getByRole('button', { name: 'Clear backup logs' })
  ).toBeDisabled()
  client.clear()
})

it('clears only the confirmed log entries when another operator changes the list', async () => {
  const user = userEvent.setup()
  const old = {
    ...task,
    task_id: 'old',
    status: 'succeeded' as const,
    result: 'Old upload',
  }
  const gone = { ...old, task_id: 'gone', result: 'Already removed' }
  const recent = { ...old, task_id: 'recent', result: 'New upload' }
  const preflight = {
    ...old,
    task_id: 'preflight',
    type: 'database_restore_preflight',
    phase: 'awaiting_confirmation',
    result: 'Ready to restore',
  }
  let tasks = [old, gone, preflight]
  let clearable = [old.task_id, gone.task_id]
  const get = vi.spyOn(api, 'get').mockImplementation(async () => ({
    data: {
      success: true,
      data: { ...status, tasks, clearable_task_ids: clearable },
    },
  }))
  let finish!: () => void
  const response = new Promise<void>((resolve) => {
    finish = resolve
  })
  const post = vi.spyOn(api, 'post').mockImplementation(async () => {
    await response
    tasks = [recent, preflight]
    clearable = [recent.task_id]
    return { data: { success: true, data: { deleted_count: 1 } } }
  })
  const success = vi.spyOn(toast, 'success')
  const client = await renderBackupView(<DatabaseBackupPage />)
  expect(
    await screen.findByRole('tab', { name: 'Cloud backup history' })
  ).toHaveAttribute('aria-selected', 'true')
  expect(
    screen.queryByRole('button', { name: 'Clear backup logs' })
  ).not.toBeInTheDocument()
  await user.click(screen.getByRole('tab', { name: 'Backup logs' }))
  const clear = screen.getByRole('button', { name: 'Clear backup logs' })
  await user.click(clear)
  let dialog = screen.getByRole('alertdialog', { name: 'Clear backup logs' })
  await user.click(within(dialog).getByRole('button', { name: 'Cancel' }))
  expect(post).not.toHaveBeenCalled()
  await waitFor(() => expect(clear).toHaveFocus())
  await user.keyboard('{Enter}')
  dialog = screen.getByRole('alertdialog', { name: 'Clear backup logs' })

  tasks = [recent, old, gone, preflight]
  clearable = [recent.task_id, old.task_id, gone.task_id]
  await act(() =>
    client.invalidateQueries({ queryKey: ['database-backup', 'status'] })
  )
  expect(dialog).toHaveAccessibleDescription(
    /Clear completed backup log entries \(2\)/
  )
  const confirm = within(dialog).getByRole('button', { name: 'Delete logs' })
  await user.click(confirm)
  expect(confirm).toBeDisabled()
  expect(within(dialog).getByRole('button', { name: 'Cancel' })).toBeDisabled()
  await user.keyboard('{Enter}{Escape}')
  expect(post).toHaveBeenCalledExactlyOnceWith(
    '/api/database-backup/logs/clear',
    { task_ids: ['old', 'gone'] }
  )
  await act(async () => finish())
  await waitFor(() =>
    expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument()
  )
  await waitFor(() =>
    expect(screen.queryByText('Old upload')).not.toBeInTheDocument()
  )
  expect(screen.getByText('New upload')).toBeVisible()
  expect(
    screen.getByRole('button', { name: 'Review restore preflight' })
  ).toBeVisible()
  expect(success).toHaveBeenCalledExactlyOnceWith(
    'Backup log entries cleared (1)'
  )
  expect(
    get.mock.calls.every(([url]) => url === '/api/database-backup/status')
  ).toBe(true)
  client.clear()
})

it('keeps the confirmation open for retry after a log cleanup fails', async () => {
  const user = userEvent.setup()
  const completed = {
    ...task,
    status: 'failed',
    phase: 'failed',
    error: 'Upload failed',
  }
  const get = vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: {
        ...status,
        tasks: [completed],
        clearable_task_ids: [task.task_id],
      },
    },
  })
  const post = vi
    .spyOn(api, 'post')
    .mockResolvedValueOnce({
      data: { success: false, message: 'Control store unavailable' },
    })
    .mockImplementationOnce(async () => {
      get.mockResolvedValue({ data: { success: true, data: status } })
      return { data: { success: true, data: { deleted_count: 1 } } }
    })
  const error = vi.spyOn(toast, 'error')
  const client = await renderBackupView(<DatabaseBackupPage />)
  await user.click(
    await screen.findByRole('button', { name: 'Clear backup logs' })
  )
  const dialog = screen.getByRole('alertdialog', { name: 'Clear backup logs' })
  const confirm = within(dialog).getByRole('button', { name: 'Delete logs' })
  await user.click(confirm)
  await waitFor(() =>
    expect(error).toHaveBeenCalledExactlyOnceWith('Control store unavailable')
  )
  await waitFor(() => expect(confirm).toBeEnabled())
  expect(dialog).toBeVisible()
  await user.click(confirm)
  await waitFor(() =>
    expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument()
  )
  expect(await screen.findByText('No backup tasks yet.')).toBeVisible()
  expect(
    screen.getByRole('button', { name: 'Clear backup logs' })
  ).toBeDisabled()
  expect(post).toHaveBeenCalledTimes(2)
  client.clear()
})

it.each([
  ['empty', [], 'No backup tasks yet.'],
  [
    'completed',
    Array.from({ length: 11 }, (_, index) => ({
      ...task,
      task_id: `completed-task-${index + 1}`,
      status: 'succeeded',
      phase: 'completed',
      result: `Verified upload ${index + 1}`,
    })),
    'Verified upload 1',
  ],
] as const)(
  'keeps %s task pagination below its log viewport and preserves settings selection and the current page after saving',
  async (_state, tasks, detail) => {
    const get = vi.spyOn(api, 'get').mockResolvedValue({
      data: { success: true, data: { ...status, tasks } },
    })
    const put = vi.spyOn(api, 'put').mockResolvedValue({
      data: {
        success: true,
        data: { ...config, interval_seconds: 43200, revision: 2 },
      },
    })
    const post = vi.spyOn(api, 'post')
    const client = await renderBackupView(
      <SidebarInset>
        <DatabaseBackupPage />
      </SidebarInset>
    )
    const tasksTab = await screen.findByRole('tab', { name: /^Backup logs/ })
    const historyTab = screen.getByRole('tab', {
      name: /^Cloud backup history/,
    })
    const settingsTab = screen.getByRole('tab', { name: /^Backup settings/ })
    const interval = screen.getByLabelText('Backup interval (hours)')
    const user = userEvent.setup()
    expect(historyTab).toHaveAttribute('aria-selected', 'true')
    expect(tasksTab).toHaveAttribute('aria-selected', 'false')
    expect(
      screen.queryByRole('navigation', { name: 'Page' })
    ).not.toBeInTheDocument()
    await user.click(tasksTab)
    await user.click(settingsTab)
    await user.clear(interval)
    await user.type(interval, '12')
    expect(tasksTab).toHaveAttribute('aria-selected', 'false')
    expect(screen.getByText(detail)).not.toBeVisible()
    expect(
      screen.queryByRole('navigation', { name: 'Page' })
    ).not.toBeInTheDocument()
    expect(within(tasksTab).queryByRole('button')).not.toBeInTheDocument()
    settingsTab.focus()
    await user.keyboard('{ArrowLeft}{Enter}')
    expect(tasksTab).toHaveFocus()
    expect(tasksTab).toHaveAttribute('aria-selected', 'true')
    const tasksPanel = screen.getByRole('tabpanel', { name: /^Backup logs/ })
    expect(tasksPanel).toBeVisible()
    const progress = screen.getByLabelText('Backup task progress')
    const pagination = screen.getByRole('navigation', { name: 'Page' })
    const page = screen.getByRole('main').firstElementChild
    expect(page).toContainElement(tasksPanel)
    const pageFooter = page?.lastElementChild
    expect(pageFooter).not.toContainElement(pagination)
    expect(tasksPanel).toContainElement(pagination)
    expect(progress).toHaveClass('min-h-104', 'grow', 'flex', 'flex-col')
    const viewport = progress.firstElementChild
    const logFooter = progress.lastElementChild
    expect(viewport).toHaveClass('min-h-0', 'flex-1')
    expect(viewport).not.toContainElement(pagination)
    expect(logFooter).toHaveClass('shrink-0')
    expect(logFooter).toContainElement(pagination)
    expect(viewport?.nextElementSibling).toBe(logFooter)
    expect(pagination).toBeVisible()
    expect(interval).toBeInTheDocument()
    expect(interval).not.toBeVisible()
    expect(screen.getByText(detail)).toBeVisible()
    expect(screen.getByRole('button', { name: 'Refresh status' })).toBeEnabled()
    if (tasks.length > 10) {
      expect(screen.queryByText('Verified upload 11')).not.toBeInTheDocument()
      await user.click(screen.getByRole('button', { name: 'Go to next page' }))
      expect(screen.getByText('Verified upload 11')).toBeVisible()
      expect(screen.queryByText(detail)).not.toBeInTheDocument()
    }
    const taskDetail = screen.getByText(
      tasks.length > 10 ? 'Verified upload 11' : detail
    )
    await user.click(historyTab)
    expect(taskDetail).not.toBeVisible()
    expect(
      screen.getByRole('region', { name: 'Cloud backup history' })
    ).toBeVisible()
    expect(
      screen.queryByRole('navigation', { name: 'Page' })
    ).not.toBeInTheDocument()
    await user.click(settingsTab)
    expect(taskDetail).toBeInTheDocument()
    expect(taskDetail).not.toBeVisible()
    expect(
      screen.queryByRole('navigation', { name: 'Page' })
    ).not.toBeInTheDocument()
    expect(screen.getByLabelText('Backup interval (hours)')).toBe(interval)
    expect(interval).toHaveValue('12')
    expect(interval).toBeVisible()
    get.mockResolvedValue({
      data: {
        success: true,
        data: {
          ...status,
          tasks,
          daily_used: 1,
          config: {
            ...config,
            revision: config.revision + 1,
            interval_seconds: 43200,
          },
        },
      },
    })
    await user.click(
      screen.getByRole('button', { name: 'Save backup settings' })
    )
    await waitFor(() =>
      expect(
        screen.getByText('Uploaded today / limit').parentElement
      ).toHaveTextContent('1 / 4')
    )
    expect(put).toHaveBeenCalledExactlyOnceWith(
      '/api/database-backup/config',
      expect.objectContaining({ interval_seconds: 43200 })
    )
    expect(settingsTab).toHaveAttribute('aria-selected', 'true')
    expect(
      screen.queryByRole('navigation', { name: 'Page' })
    ).not.toBeInTheDocument()
    expect(screen.getByLabelText('Backup interval (hours)')).toBe(interval)
    expect(interval).toHaveValue('12')
    await user.click(tasksTab)
    expect(taskDetail).toBeVisible()
    const restoredPagination = screen.getByRole('navigation', { name: 'Page' })
    expect(restoredPagination).toBeVisible()
    expect(progress.lastElementChild).toContainElement(restoredPagination)
    expect(pageFooter).not.toContainElement(restoredPagination)
    if (tasks.length > 10) {
      expect(
        screen.getByRole('button', { name: 'Go to next page' })
      ).toBeDisabled()
    }
    expect(post).not.toHaveBeenCalled()
    client.clear()
  }
)

it.each([
  [
    'failed task',
    {
      ...task,
      task_id: 'old-failure',
      status: 'failed',
      phase: 'failed',
      error: 'Previous upload failed',
    },
  ],
  [
    'prepared restore',
    {
      ...task,
      task_id: 'old-preflight',
      type: 'database_restore_preflight',
      status: 'succeeded',
      phase: 'awaiting_confirmation',
    },
  ],
] as const)(
  'keeps an older %s accessible without interrupting settings after the latest task succeeds',
  async (_history, olderTask) => {
    vi.spyOn(api, 'get').mockResolvedValue({
      data: {
        success: true,
        data: {
          ...status,
          tasks: [
            {
              ...task,
              task_id: 'latest-success',
              status: 'succeeded',
              phase: 'completed',
              result: 'Latest upload verified',
            },
            olderTask,
          ],
        },
      },
    })
    const post = vi.spyOn(api, 'post')
    const client = await renderBackupView(<DatabaseBackupPage />)
    const tasksTab = await screen.findByRole('tab', { name: /^Backup logs/ })
    expect(tasksTab).toHaveAttribute('aria-selected', 'false')
    await userEvent.click(tasksTab)
    await userEvent.click(screen.getByRole('tab', { name: /^Backup settings/ }))
    await act(async () => {
      await client.invalidateQueries({
        queryKey: ['database-backup', 'status'],
      })
    })
    expect(tasksTab).toHaveAttribute('aria-selected', 'false')
    expect(screen.getByText('Latest upload verified')).not.toBeVisible()
    await userEvent.click(tasksTab)
    expect(screen.getByText('Latest upload verified')).toBeVisible()
    if (olderTask.phase === 'awaiting_confirmation') {
      expect(
        screen.getByRole('button', { name: 'Review restore preflight' })
      ).toBeEnabled()
    } else {
      expect(screen.getByText(olderTask.error)).toBeVisible()
    }
    expect(post).not.toHaveBeenCalled()
    client.clear()
  }
)

it('keeps a dirty settings tab open when a new active task arrives during a status refresh', async () => {
  const get = vi.spyOn(api, 'get').mockResolvedValue({
    data: { success: true, data: { ...status, tasks: [task] } },
  })
  const client = await renderBackupView(<DatabaseBackupPage />)
  const user = userEvent.setup()
  expect(
    await screen.findByRole('tab', { name: /^Backup logs/ })
  ).toHaveAttribute('aria-selected', 'true')

  type StatusResponse = {
    data: { success: boolean; data: typeof status }
  }
  let resolveSameTask!: (response: StatusResponse) => void
  const sameTask = new Promise<StatusResponse>((resolve) => {
    resolveSameTask = resolve
  })
  get.mockReturnValueOnce(sameTask)
  await user.click(screen.getByRole('button', { name: 'Refresh status' }))
  expect(screen.getByRole('button', { name: 'Refresh status' })).toBeDisabled()
  await user.click(screen.getByRole('tab', { name: /^Backup settings/ }))
  const interval = screen.getByLabelText('Backup interval (hours)')
  await user.clear(interval)
  await user.type(interval, '12')
  await act(async () => {
    resolveSameTask({
      data: {
        success: true,
        data: { ...status, tasks: [task], daily_used: 1 },
      },
    })
  })
  const quota = screen.getByText('Uploaded today / limit').parentElement
  await waitFor(() => expect(quota).toHaveTextContent('1 / 4'))
  expect(screen.getByRole('tab', { name: /^Backup logs/ })).toHaveAttribute(
    'aria-selected',
    'false'
  )
  expect(screen.getByLabelText('Backup interval (hours)')).toBe(interval)
  expect(interval).toHaveValue('12')

  let resolveNewTask!: (response: StatusResponse) => void
  const newTask = new Promise<StatusResponse>((resolve) => {
    resolveNewTask = resolve
  })
  get.mockReturnValueOnce(newTask)
  await user.click(screen.getByRole('tab', { name: /^Backup logs/ }))
  await user.click(screen.getByRole('button', { name: 'Refresh status' }))
  await user.click(screen.getByRole('tab', { name: /^Backup settings/ }))
  await act(async () => {
    resolveNewTask({
      data: {
        success: true,
        data: {
          ...status,
          tasks: [{ ...task, task_id: 'next-backup-task', phase: 'uploading' }],
        },
      },
    })
  })
  await waitFor(() => expect(get).toHaveBeenCalledTimes(3))
  expect(screen.getByRole('tab', { name: /^Backup settings/ })).toHaveAttribute(
    'aria-selected',
    'true'
  )
  expect(interval).toHaveValue('12')
  await user.click(screen.getByRole('tab', { name: /^Backup logs/ }))
  expect(screen.getByText('Uploading backup')).toBeVisible()
  client.clear()
})

it('keeps an edited draft across a newer saved revision and reviews it before any save', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: { success: true, data: status },
  })
  const post = vi.spyOn(api, 'post')
  const put = vi.spyOn(api, 'put').mockResolvedValue({
    data: {
      success: true,
      data: {
        ...config,
        revision: 3,
        bucket: 'next-bucket',
        retention_days: 7,
      },
    },
  })
  const client = await renderBackupView(<DatabaseBackupPage />)
  const user = userEvent.setup()
  await user.click(await screen.findByRole('tab', { name: 'Backup settings' }))
  const retention = screen.getByLabelText('R2 maximum retention (days)')
  await user.type(retention, '7')
  await act(async () => {
    client.setQueriesData(
      { queryKey: ['database-backup', 'status'] },
      {
        ...status,
        config: { ...config, revision: 2, bucket: 'next-bucket' },
      }
    )
  })
  const save = screen.getByRole('button', { name: 'Save backup settings' })
  await waitFor(() => expect(save).toBeDisabled())
  expect(retention).toHaveValue('7')
  expect(screen.getByLabelText('Bucket name')).toHaveValue(config.bucket)
  expect(screen.getByRole('button', { name: 'Test connection' })).toBeDisabled()
  await user.click(
    screen.getByRole('button', { name: 'Review latest settings' })
  )
  expect(screen.getByLabelText('Bucket name')).toHaveValue('next-bucket')
  expect(retention).toHaveValue('7')
  expect(post).not.toHaveBeenCalled()
  await user.click(save)
  await waitFor(() =>
    expect(put).toHaveBeenCalledExactlyOnceWith(
      '/api/database-backup/config',
      expect.objectContaining({
        revision: 2,
        bucket: 'next-bucket',
        retention_days: 7,
      })
    )
  )
  client.clear()
})

it('keeps the top switch and saved schedule while an invalid save returns to settings and focuses the field', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: {
        ...status,
        config: { ...config, enabled: true, schedule_enabled: true },
      },
    },
  })
  const put = vi.spyOn(api, 'put').mockResolvedValue({
    data: { success: true, data: { ...config, revision: 2 } },
  })
  const post = vi.spyOn(api, 'post')
  const client = await renderBackupView(<DatabaseBackupPage />)
  const user = userEvent.setup()
  const backupButton = await screen.findByRole('button', {
    name: 'Back up now',
  })
  const toggle = screen.getByRole('switch', { name: 'Enable R2 backups' })
  await user.click(screen.getByRole('tab', { name: /^Backup settings/ }))
  expect(screen.getAllByRole('switch')).toEqual([toggle])
  expect(
    screen.queryByRole('switch', { name: 'Automatic backups' })
  ).not.toBeInTheDocument()
  const interval = screen.getByLabelText('Backup interval (hours)')
  expect(interval).toBeEnabled()
  await user.clear(interval)
  await user.type(interval, '12')
  expect(backupButton).toHaveClass('h-7', 'text-xs', 'font-normal')
  expect(screen.getByText('Enable R2 backups')).toHaveClass(
    'text-xs',
    'font-normal',
    'text-muted-foreground'
  )
  expect(toggle).toBeChecked()
  backupButton.focus()
  await user.tab()
  expect(toggle).toHaveFocus()
  await user.keyboard(' ')
  expect(toggle).not.toBeChecked()
  expect(put).not.toHaveBeenCalled()
  expect(post).not.toHaveBeenCalled()
  await user.clear(interval)
  await user.click(screen.getByRole('tab', { name: /^Backup logs/ }))
  expect(interval).not.toBeVisible()
  await user.click(screen.getByRole('button', { name: 'Save backup settings' }))
  await waitFor(() =>
    expect(
      screen.getByRole('tab', { name: /^Backup settings/ })
    ).toHaveAttribute('aria-selected', 'true')
  )
  expect(interval).toBeVisible()
  expect(interval).toHaveAttribute('aria-invalid', 'true')
  expect(interval).toHaveFocus()
  expect(put).not.toHaveBeenCalled()
  await user.type(interval, '12')
  await user.click(screen.getByRole('tab', { name: /^Backup logs/ }))
  await user.click(screen.getByRole('button', { name: 'Save backup settings' }))
  await waitFor(() =>
    expect(put).toHaveBeenCalledWith(
      '/api/database-backup/config',
      expect.objectContaining({
        enabled: false,
        schedule_enabled: true,
        interval_seconds: 43200,
        capacity_bytes: 10737418240,
      })
    )
  )
  client.clear()
})

it.each([
  ['local status', (signal: AbortSignal) => getBackupStatus(signal), status],
  [
    'restore preflight',
    (signal: AbortSignal) => getRestorePreflight('selected', signal),
    { task },
  ],
] as const)(
  'keeps a fresh %s request independent of a superseded one',
  async (_name, read, result) => {
    const original = api.defaults.adapter
    const previous = new AbortController()
    let finish!: () => void
    const oldRequest = new Promise<void>((resolve) => {
      finish = resolve
    })
    const adapter = vi.fn<AxiosAdapter>(async (config) => {
      if (config.signal === previous.signal) {
        await oldRequest
      }
      return {
        data: { success: true, data: result },
        status: 200,
        statusText: 'OK',
        headers: {},
        config,
      }
    })
    api.defaults.adapter = adapter
    try {
      const stale = expect(read(previous.signal)).rejects.toMatchObject({
        code: 'ERR_CANCELED',
      })
      await waitFor(() => expect(adapter).toHaveBeenCalledTimes(1))
      previous.abort()
      const fresh = read(new AbortController().signal)
      finish()
      await stale
      await expect(fresh).resolves.toEqual(result)
      expect(adapter).toHaveBeenCalledTimes(2)
    } finally {
      finish()
      api.defaults.adapter = original
    }
  }
)

it('checks the executor for accepted work when a manual backup response is lost', async () => {
  const get = vi
    .spyOn(api, 'get')
    .mockResolvedValueOnce({ data: { success: true, data: status } })
    .mockResolvedValue({
      data: { success: true, data: { ...status, tasks: [task] } },
    })
  const post = vi
    .spyOn(api, 'post')
    .mockRejectedValue(new Error('Connection lost'))
  const client = await renderBackupView(<DatabaseBackupPage />)
  const backup = await screen.findByRole('button', { name: 'Back up now' })
  await userEvent.click(backup)
  await waitFor(() => expect(get).toHaveBeenCalledTimes(2))
  expect(backup).toBeDisabled()
  expect(screen.getByRole('tab', { name: 'Backup logs' })).toHaveAttribute(
    'aria-selected',
    'true'
  )
  expect(post).toHaveBeenCalledExactlyOnceWith(
    '/api/database-backup/backup',
    {}
  )
  client.clear()
})

it('polls visible task progress without downloading history and refreshes the overview on completion', async () => {
  vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'performance'] })
  let completed = false
  let changedPolicy = false
  const get = vi.spyOn(api, 'get').mockImplementation(async (url) => {
    const latest = completed
      ? { ...task, status: 'succeeded', phase: 'completed', progress: 100 }
      : { ...task, phase: 'uploading', progress: 70 }
    if (url.endsWith('/tasks/task-one')) {
      return { data: { success: true, data: latest } }
    }
    return {
      data: {
        success: true,
        data: {
          ...status,
          config: changedPolicy
            ? { ...config, revision: 2, retention_days: 7 }
            : config,
          tasks: [completed ? latest : task],
          daily_used: completed ? 1 : 0,
        },
      },
    }
  })
  const client = await renderBackupView(<DatabaseBackupPage />)
  expect(
    await screen.findByText('Exporting a consistent snapshot')
  ).toBeVisible()
  act(() => focusManager.setFocused(false))
  await act(async () => vi.advanceTimersByTimeAsync(4000))
  expect(get.mock.calls.map(([url]) => url)).toEqual([
    '/api/database-backup/status',
  ])
  act(() => focusManager.setFocused(true))
  await act(async () => vi.advanceTimersByTimeAsync(2000))
  expect(await screen.findByText('Uploading backup')).toBeVisible()
  expect(
    get.mock.calls.filter(([url]) => url.endsWith('/status'))
  ).toHaveLength(1)
  changedPolicy = true
  await act(async () => vi.advanceTimersByTimeAsync(30_000))
  expect(await screen.findByText('Retention limit: 7 days')).toBeVisible()
  completed = true
  await act(async () => vi.advanceTimersByTimeAsync(2000))
  await waitFor(() =>
    expect(
      screen.getByText('Uploaded today / limit').parentElement
    ).toHaveTextContent('1 / 4')
  )
  expect(screen.getByRole('button', { name: 'Back up now' })).toBeEnabled()
  client.clear()
})

it.each([
  [400, 'Backup task was not found', true],
  [400, 'Cannot read backup progress', false],
  [403, 'Access denied', false],
] as const)(
  'handles progress polling failure %s / %s without hiding other errors',
  async (code, message, removed) => {
    vi.useFakeTimers({
      toFake: ['setInterval', 'clearInterval', 'performance'],
    })
    const get = vi
      .spyOn(api, 'get')
      .mockResolvedValueOnce({
        data: { success: true, data: { ...status, tasks: [task] } },
      })
      .mockRejectedValueOnce({
        response: { status: code, data: { message_key: message } },
      })
      .mockResolvedValue({ data: { success: true, data: status } })
    const client = await renderBackupView(<DatabaseBackupPage />)
    expect(
      await screen.findByText('Exporting a consistent snapshot')
    ).toBeVisible()
    await act(async () => vi.advanceTimersByTimeAsync(2000))
    expect(
      await screen.findByText(removed ? 'No backup tasks yet.' : message)
    ).toBeVisible()
    const urls = get.mock.calls.map(([url]) => url)
    const initial = [
      '/api/database-backup/status',
      '/api/database-backup/tasks/task-one',
    ]
    expect(urls).toEqual(
      removed ? [...initial, '/api/database-backup/status'] : initial
    )
    if (removed) expect(screen.queryByText(message)).not.toBeInTheDocument()
    client.clear()
  }
)

it('withdraws the previous account’s draft and active task as soon as its identity changes', async () => {
  const get = vi.spyOn(api, 'get').mockResolvedValue({
    data: { success: true, data: { ...status, tasks: [task] } },
  })
  const client = await renderBackupView(<DatabaseBackupPage />)
  await userEvent.click(
    await screen.findByRole('tab', { name: 'Backup settings' })
  )
  await userEvent.type(
    screen.getByLabelText('R2 Secret Access Key'),
    'draft-for-first-account'
  )
  const secondUser = { id: 2, username: 'next-root', role: ROLE.SUPER_ADMIN }
  get.mockResolvedValue({
    data: {
      success: true,
      data: { ...status, config: { ...config, bucket: 'second-bucket' } },
    },
  })
  await act(async () => useAuthStore.getState().auth.setUser(secondUser))
  await userEvent.click(
    await screen.findByRole('tab', { name: 'Backup settings' })
  )
  expect(screen.getByLabelText('R2 Secret Access Key')).toHaveValue('')
  expect(screen.getByLabelText('Bucket name')).toHaveValue('second-bucket')
  await act(async () =>
    useAuthStore.getState().auth.setUser({ ...secondUser, role: ROLE.ADMIN })
  )
  expect(
    screen.queryByRole('button', { name: 'Back up now' })
  ).not.toBeInTheDocument()
  client.clear()
})

it('withdraws cached backup controls when a local status refresh loses permission', async () => {
  const get = vi
    .spyOn(api, 'get')
    .mockResolvedValue({ data: { success: true, data: status } })
  const client = await renderBackupView(<DatabaseBackupPage />)
  const user = userEvent.setup()
  await user.click(await screen.findByRole('tab', { name: 'Backup logs' }))
  get.mockRejectedValueOnce({
    response: { status: 403, data: { message: 'Access denied' } },
  })
  await user.click(screen.getByRole('button', { name: 'Refresh status' }))
  expect(await screen.findByText('Access denied')).toBeVisible()
  expect(
    screen.queryByRole('button', { name: 'Back up now' })
  ).not.toBeInTheDocument()
  client.clear()
})

it('shows a local status refresh error and keeps the editable draft on retry', async () => {
  const get = vi
    .spyOn(api, 'get')
    .mockResolvedValue({ data: { success: true, data: status } })
  const client = await renderBackupView(<DatabaseBackupPage />)
  const user = userEvent.setup()
  await user.click(await screen.findByRole('tab', { name: 'Backup settings' }))
  await user.type(screen.getByLabelText('R2 maximum retention (days)'), '7')
  await user.click(screen.getByRole('tab', { name: 'Backup logs' }))
  get.mockRejectedValueOnce(new Error('Executor temporarily unavailable'))
  await user.click(screen.getByRole('button', { name: 'Refresh status' }))
  expect(
    await screen.findByText('Executor temporarily unavailable')
  ).toBeVisible()
  await user.click(screen.getByRole('button', { name: 'Refresh status' }))
  await waitFor(() =>
    expect(
      screen.queryByText('Executor temporarily unavailable')
    ).not.toBeInTheDocument()
  )
  await user.click(screen.getByRole('tab', { name: 'Backup settings' }))
  expect(screen.getByLabelText('R2 maximum retention (days)')).toHaveValue('7')
  client.clear()
})

it('shows the executor failure reason when backup settings cannot load', async () => {
  vi.spyOn(api, 'get').mockRejectedValue(
    new Error('The persistent backup executor is unavailable')
  )
  const client = await renderBackupView(<DatabaseBackupPage />)
  expect(
    await screen.findByText('The persistent backup executor is unavailable')
  ).toBeVisible()
  client.clear()
})

it.each([
  ['17.6', 'PostgreSQL 18.0 or later is required'],
  ['18.1', 'The current database or backup tool is unsupported.'],
])(
  'blocks backup on postgres %s and keeps the failure reason visible: %s',
  async (version, reason) => {
    vi.spyOn(api, 'get').mockResolvedValue({
      data: {
        success: true,
        data: {
          ...status,
          config: { ...config, enabled: true },
          database: {
            ...status.database,
            version,
            supported: false,
            reason,
          },
        },
      },
    })
    const client = await renderBackupView(<DatabaseBackupPage />)
    expect(await screen.findByText(`postgres ${version}`)).toBeVisible()
    expect(screen.getByText(reason)).toBeVisible()
    expect(screen.getByRole('button', { name: 'Back up now' })).toBeDisabled()
    client.clear()
  }
)

it('holds new uploads for outstanding reservations without counting them as successes or blocking reupload', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: {
        ...status,
        daily_used: 1,
        daily_reserved: 3,
        local: { ...manifest, valid: true, path: '/data/backups/latest.dump' },
      },
    },
  })
  const client = await renderBackupView(<DatabaseBackupPage />)
  const backup = await screen.findByRole('button', { name: 'Back up now' })
  expect(backup).toBeDisabled()
  expect(backup).toHaveAccessibleDescription(
    'Upload quota is reserved for unverified backups (3 pending)'
  )
  expect(
    screen.getByText('Uploaded today / limit').parentElement
  ).toHaveTextContent('1 / 4')
  expect(
    screen.getByRole('button', { name: 'Re-upload local backup' })
  ).toBeEnabled()
  await act(async () => {
    client.setQueriesData(
      { queryKey: ['database-backup', 'status'] },
      {
        ...status,
        daily_used: 1,
        daily_reserved: 2,
      }
    )
  })
  await waitFor(() => expect(backup).toBeEnabled())
  await act(async () => {
    client.setQueriesData(
      { queryKey: ['database-backup', 'status'] },
      {
        ...status,
        daily_used: 1,
      }
    )
  })
  expect(backup).toBeEnabled()
  client.clear()
})

it('does not report the daily quota as exhausted before a limit is configured', () => {
  render(
    <BackupStatusOverview
      status={{
        ...status,
        config: { ...config, daily_limit: 0, capacity_bytes: 0 },
      }}
      busy={false}
      onAction={vi.fn()}
    />
  )
  expect(screen.queryByText('Daily limit reached')).not.toBeInTheDocument()
  expect(
    screen.getByText('Uploaded today / limit').parentElement
  ).toHaveTextContent('0 / Not configured')
  expect(screen.getByRole('button', { name: 'Back up now' })).toBeDisabled()
})

it('shows persisted task phases and leaves the configured schedule unchanged after manual backup', async () => {
  const get = vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: {
        ...status,
        config: { ...config, enabled: true, schedule_enabled: true },
      },
    },
  })
  const post = vi.spyOn(api, 'post').mockImplementation(async () => {
    get.mockResolvedValue({
      data: {
        success: true,
        data: {
          ...status,
          config: { ...config, enabled: true, schedule_enabled: true },
          tasks: [task],
        },
      },
    })
    return { data: { success: true, data: task } }
  })
  const put = vi.spyOn(api, 'put')
  const client = await renderBackupView(<DatabaseBackupPage />)
  await userEvent.click(
    await screen.findByRole('button', { name: 'Back up now' })
  )
  expect(
    await screen.findByText('Exporting a consistent snapshot')
  ).toBeVisible()
  expect(post).toHaveBeenCalledWith('/api/database-backup/backup', {})
  expect(put).not.toHaveBeenCalled()
  client.clear()
})

it('sorts cloud history by snapshot time without displaying IDs and keeps damaged backups unavailable', async () => {
  const onRestore = vi.fn()
  render(
    <BackupHistory
      restoreDisabled={false}
      onRestore={onRestore}
      backups={[
        {
          ...manifest,
          id: 'older-snapshot',
          snapshot_at: 100,
          uploaded_at: 500,
          restorable: true,
          reason: '',
          expires_at: 604900,
        },
        {
          ...manifest,
          id: 'newer-damaged-snapshot',
          snapshot_at: 200,
          uploaded_at: 250,
          restorable: false,
          reason: 'Backup checksum mismatch',
          expires_at: 605000,
        },
      ]}
    />
  )
  const rows = screen.getAllByRole('row')
  expect(
    screen.getByRole('table', { name: 'Cloud backup history' })
  ).toHaveClass(
    'min-w-192',
    '[&_td]:text-xs',
    '[&_td]:font-normal',
    '[&_td]:px-3',
    '[&_td]:py-2',
    '[&_tbody>tr]:h-14'
  )
  expect(rows[0]).toHaveClass('[background-color:var(--table-header)]')
  expect(
    screen.getByRole('columnheader', { name: 'Snapshot time' })
  ).toBeVisible()
  expect(
    screen.getByRole('columnheader', { name: 'Upload completed' })
  ).toBeVisible()
  expect(screen.getByRole('columnheader', { name: 'Expires at' })).toBeVisible()
  expect(screen.getByRole('columnheader', { name: 'Actions' })).toHaveClass(
    'sticky',
    'right-0',
    '[background-color:var(--table-header)]'
  )
  expect(screen.queryByText('newer-damaged-snapshot')).not.toBeInTheDocument()
  expect(screen.queryByText('older-snapshot')).not.toBeInTheDocument()
  for (const timestamp of [200, 250, 605000]) {
    const time = within(rows[1]).getByText(formatTimestampToDate(timestamp))
    expect(time).toBeVisible()
    expect(time).toHaveAttribute(
      'datetime',
      new Date(timestamp * 1000).toISOString()
    )
    expect(time).toHaveClass('w-[10ch]', 'whitespace-normal')
  }
  expect(within(rows[1]).getByText('Backup checksum mismatch')).toBeVisible()
  expect(
    within(rows[1]).getByRole('button', {
      name: 'Restore backup newer-damaged-snapshot',
    })
  ).toBeDisabled()
  const restore = within(rows[2]).getByRole('button', {
    name: 'Restore backup older-snapshot',
  })
  expect(restore).toBeEnabled()
  expect(restore.closest('td')).toHaveClass(
    'sticky',
    'right-0',
    'bg-background'
  )
  expect(within(rows[2]).getByText(formatTimestampToDate(604900))).toBeVisible()
  await userEvent.click(restore)
  expect(onRestore).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({ id: 'older-snapshot', snapshot_at: 100 })
  )
})

it('keeps cleanup failures and the local recovery copy visible without expansion', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: {
        ...status,
        config: { ...config, enabled: true },
        daily_used: 4,
        local: {
          ...manifest,
          path: '/data/backups/latest.dump',
          valid: true,
          error: '',
        },
        cleanup: {
          last_run_at: 100,
          next_run_at: 200,
          deleted_count: 2,
          freed_bytes: 4096,
          error: 'R2 delete failed',
        },
      },
    },
  })
  const client = await renderBackupView(<DatabaseBackupPage />)
  expect(
    await screen.findByRole('button', { name: 'Back up now' })
  ).toBeDisabled()
  expect(screen.getByText('Daily limit reached')).toBeVisible()
  expect(screen.getByText('R2 delete failed')).toBeVisible()
  expect(screen.getByText('/data/backups/latest.dump')).toBeVisible()
  expect(
    screen.getByRole('button', { name: 'Copy local backup path' })
  ).toBeEnabled()
  expect(
    screen.getByRole('button', { name: 'Re-upload local backup' })
  ).toBeEnabled()
  expect(screen.getByText(formatTimestampToDate(100))).toBeVisible()
  expect(screen.getByText(formatTimestampToDate(200))).toBeVisible()
  expect(screen.getByText('4.1 KB')).toBeVisible()
  client.clear()
})

it.each([
  [
    'local update',
    { local_error: 'Local backup update failed' },
    'Local backup update failed',
  ],
  [
    'local integrity',
    {
      local: {
        ...manifest,
        path: '/data/backups/latest.dump',
        valid: false,
        error: 'Backup checksum mismatch',
      },
    },
    'Backup checksum mismatch',
  ],
  [
    'restore coordination',
    {
      restore_available: false,
      restore_reason: 'A gateway node is unavailable',
    },
    'A gateway node is unavailable',
  ],
  [
    'cloud inventory',
    { error: 'R2 capacity could not be verified' },
    'R2 capacity could not be verified',
  ],
] as const)(
  'keeps the %s failure visible alongside the technical details',
  async (_source, overrides, message) => {
    vi.spyOn(api, 'get').mockResolvedValue({
      data: { success: true, data: { ...status, ...overrides } },
    })
    const client = await renderBackupView(<DatabaseBackupPage />)
    expect(await screen.findByText(message)).toBeVisible()
    expect(screen.getByText('pg_dump 18.1')).toBeVisible()
    client.clear()
  }
)

it('opens failed restore tasks and shows both the failure reason and completed rollback result', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: {
        ...status,
        tasks: [
          {
            ...task,
            type: 'database_restore',
            status: 'failed',
            phase: 'failed',
            error: 'Restore failed',
            result: 'The previous database was recovered',
          },
        ],
      },
    },
  })
  const client = await renderBackupView(<DatabaseBackupPage />)
  expect(
    await screen.findByRole('tab', { name: /^Backup logs/ })
  ).toHaveAttribute('aria-selected', 'true')
  expect(screen.getByText('Restore failed')).toBeVisible()
  expect(screen.getByText('The previous database was recovered')).toBeVisible()
  client.clear()
})

it('translates structured R2 task errors and fills in the operation, HTTP status and code', async () => {
  i18next.addResourceBundle('zhCN', 'translation', zhLocale.translation)
  await act(() => i18next.changeLanguage('zhCN'))
  try {
    render(
      <BackupTaskProgress
        tasks={[
          {
            ...task,
            status: 'failed',
            phase: 'failed',
            error: 'R2 request failed',
            error_message: {
              key: 'R2 {{operation}} failed (HTTP {{status}}, code {{code}})',
              params: {
                operation: 'UploadPart',
                status: 501,
                code: 'NotImplemented',
              },
            },
          },
        ]}
      />
    )
    expect(
      screen.getByText(
        'R2 UploadPart 失败（HTTP 501，错误代码 NotImplemented）'
      )
    ).toBeVisible()
    expect(
      screen.queryByText(/\{\{(?:operation|status|code)\}\}/)
    ).not.toBeInTheDocument()
  } finally {
    i18next.removeResourceBundle('zhCN', 'translation')
  }
})

it('updates numeric formatting when the viewer changes interface language', async () => {
  render(
    <BackupStatusOverview
      status={{
        ...status,
        daily_used: 1234,
        config: {
          ...config,
          daily_limit: 5678,
          capacity_bytes: 1.5 * 1024 ** 3,
        },
        capacity_known: true,
        bucket_used_bytes: 1234567,
        bucket_usage_known: true,
        bucket_usage_checked_at: 0,
        bucket_usage_error: '',
      }}
      busy={false}
      onAction={vi.fn()}
    />
  )
  const quota = screen.getByText('Uploaded today / limit').parentElement
  const deployment = screen.getByText(
    'Deployment backups / limit'
  ).parentElement
  const bucket = screen.getByText('R2 bucket usage').parentElement
  for (const [language, quotaText, limitText, bucketText] of [
    ['en', '1,234 / 5,678', '1.5 GiB', '1.2 MB'],
    ['zhCN', '1,234 / 5,678', '1.5 GiB', '1.2 MB'],
    ['zhTW', '1,234 / 5,678', '1.5 GiB', '1.2 MB'],
    ['fr', '1\u202f234 / 5\u202f678', '1,5 GiB', '1,2 MB'],
    ['ru', '1\u00a0234 / 5\u00a0678', '1,5 GiB', '1,2 MB'],
    ['ja', '1,234 / 5,678', '1.5 GiB', '1.2 MB'],
    ['vi', '1.234 / 5.678', '1,5 GiB', '1,2 MB'],
    [
      'invalid_locale',
      `${formatNumber(1234)} / ${formatNumber(5678)}`,
      `${formatNumber(1.5)} GiB`,
      formatBytes(1234567),
    ],
  ]) {
    await act(() => i18next.changeLanguage(language))
    expect(quota?.textContent).toContain(quotaText)
    expect(deployment).toHaveTextContent(limitText, {
      normalizeWhitespace: false,
    })
    expect(bucket).toHaveTextContent(bucketText, { normalizeWhitespace: false })
  }
})

it('shows the actual size of a damaged cloud object while keeping restoration disabled', () => {
  render(
    <BackupHistory
      backups={[
        {
          ...manifest,
          actual_size: 3500,
          restorable: false,
          reason: 'Backup size verification failed',
          expires_at: null,
        },
      ]}
      restoreDisabled={false}
      onRestore={vi.fn()}
    />
  )
  expect(screen.getByText('3.5 KB')).toBeVisible()
  expect(
    screen.getByRole('button', { name: 'Restore backup backup-one' })
  ).toBeDisabled()
})
