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
import { Link } from '@tanstack/react-router'
import { act, cleanup, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import i18next from 'i18next'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import fr from '@/i18n/locales/fr.json'
import { api } from '@/lib/api'
import { ROLE } from '@/lib/roles'
import { useAuthStore } from '@/stores/auth-store'

import { SettingsPageFrame } from '../../components/settings-page-frame'
import { BackupWorkspace } from '../backup-workspace'
import {
  backupConfigInput,
  backupConfigSchema,
  backupFormDefaults,
  parseR2AccountInput,
} from '../config-schema'
import { DatabaseBackupPage } from '../index'
import type { BackupConfig } from '../types'
import { config, status, task, renderBackupView } from './fixtures'

beforeEach(() => {
  useAuthStore
    .getState()
    .auth.setUser({ id: 1, username: 'root', role: ROLE.SUPER_ADMIN })
})

afterEach(() => {
  cleanup()
  useAuthStore.getState().auth.reset()
  vi.restoreAllMocks()
})

function BackupWorkspaceFixture(props: {
  config: BackupConfig
  onSaved: () => Promise<void>
}) {
  return (
    <BackupWorkspace
      status={{ ...status, config: props.config }}
      onRefresh={props.onSaved}
      busy={false}
      refreshing={false}
      onReviewPreflight={vi.fn()}
      onAction={vi.fn()}
      onPreflight={vi.fn()}
    />
  )
}

it('retains an unsaved secret across all tabs and guards leaving the page', async () => {
  const client = await renderBackupView(
    <SettingsPageFrame title='Database backup'>
      <Link to='/' hash='leave-settings'>
        Navigate away
      </Link>
      <BackupWorkspaceFixture config={config} onSaved={async () => undefined} />
    </SettingsPageFrame>
  )
  const user = userEvent.setup()
  await user.click(screen.getByRole('tab', { name: 'Backup settings' }))
  const secret = screen.getByLabelText('R2 Secret Access Key')
  await user.type(secret, 'new-secret')
  const event = new Event('beforeunload', { cancelable: true })
  window.dispatchEvent(event)
  expect(event.defaultPrevented).toBe(true)
  await user.click(screen.getByRole('link', { name: 'Navigate away' }))
  const dialog = await screen.findByRole('alertdialog', {
    name: 'Unsaved changes',
  })
  await user.click(within(dialog).getByRole('button', { name: 'Stay' }))
  expect(secret).toHaveValue('new-secret')
  await user.click(screen.getByRole('tab', { name: 'Cloud backup history' }))
  await user.click(screen.getByRole('tab', { name: 'Backup logs' }))
  expect(secret).not.toBeVisible()
  await user.click(screen.getByRole('tab', { name: 'Backup settings' }))
  expect(secret).toHaveValue('new-secret')
  expect(screen.getByText('Unsaved changes')).toBeVisible()
  client.clear()
})

it('reveals explicitly opened logs and preserves the reading position on automatic tab changes', async () => {
  const previousLanguage = i18next.language
  const previousFrench = i18next.getResourceBundle('fr', 'translation')
  i18next.addResourceBundle('fr', 'translation', fr.translation)
  await i18next.changeLanguage('fr')
  try {
    vi.spyOn(api, 'get').mockResolvedValue({
      data: { success: true, data: status },
    })
    const client = await renderBackupView(<DatabaseBackupPage />)
    const user = userEvent.setup()
    const tabList = await screen.findByRole('tablist')
    const history = screen.getByRole('tab', {
      name: fr.translation['Cloud backup history'],
    })
    const logs = screen.getByRole('tab', {
      name: fr.translation['Backup logs'],
    })
    const scrollIntoView = vi.spyOn(HTMLElement.prototype, 'scrollIntoView')
    vi.mocked(window.scrollTo).mockClear()
    tabList.scrollTop = 12
    Object.defineProperties(tabList, {
      clientWidth: { configurable: true, value: 180 },
      scrollWidth: { configurable: true, value: 600 },
      scrollTo: {
        configurable: true,
        value: (options: ScrollToOptions) => {
          tabList.scrollLeft = options.left ?? tabList.scrollLeft
          tabList.scrollTop = options.top ?? tabList.scrollTop
        },
      },
    })
    Object.defineProperties(logs, {
      offsetParent: { configurable: true, value: tabList },
      offsetLeft: { configurable: true, value: 170 },
      offsetWidth: { configurable: true, value: 170 },
      scrollTo: { configurable: true, value: () => undefined },
    })
    vi.spyOn(tabList, 'getBoundingClientRect').mockReturnValue(
      new DOMRect(40, -300, 180, 44)
    )
    vi.spyOn(history, 'getBoundingClientRect').mockImplementation(
      () => new DOMRect(40 - tabList.scrollLeft, -300, 150, 32)
    )
    vi.spyOn(logs, 'getBoundingClientRect').mockImplementation(
      () => new DOMRect(210 - tabList.scrollLeft, -300, 170, 32)
    )

    history.focus()
    await user.keyboard('{ArrowRight}')
    expect(logs).toHaveFocus()
    expect(history).toHaveAttribute('aria-selected', 'true')
    expect(tabList.scrollLeft).toBe(160)
    expect(scrollIntoView).not.toHaveBeenCalled()
    await user.keyboard('{Enter}')
    expect(logs).toHaveAttribute('aria-selected', 'true')
    expect(tabList.scrollTop).toBe(12)
    expect(scrollIntoView.mock.contexts).toContain(
      screen.getByRole('navigation', { name: fr.translation.Page })
        .parentElement
    )
    scrollIntoView.mockClear()

    await user.click(history)
    tabList.scrollLeft = 0
    await act(async () => {
      client.setQueriesData(
        { queryKey: ['database-backup', 'status'] },
        {
          ...status,
          tasks: [task],
        }
      )
    })
    await waitFor(() => expect(logs).toHaveAttribute('aria-selected', 'true'))
    expect(logs).toHaveAttribute('aria-selected', 'true')
    expect(tabList.scrollLeft).toBe(160)
    expect(tabList.scrollTop).toBe(12)
    expect(history).toHaveFocus()
    expect(window.scrollTo).not.toHaveBeenCalled()
    expect(scrollIntoView).not.toHaveBeenCalled()
    client.clear()
  } finally {
    await act(() => i18next.changeLanguage(previousLanguage))
    i18next.removeResourceBundle('fr', 'translation')
    if (previousFrench) {
      i18next.addResourceBundle('fr', 'translation', previousFrench)
    }
  }
})

it.each([
  ['R2 connection', { ...config, secret_configured: false }],
  ['capacity', { ...config, capacity_bytes: 0 }],
  ['daily limit', { ...config, daily_limit: 0 }],
] as const)(
  'starts on settings instead of cloud history when the %s is incomplete',
  async (_name, incomplete) => {
    const client = await renderBackupView(
      <SettingsPageFrame title='Database backup'>
        <BackupWorkspaceFixture
          config={incomplete}
          onSaved={async () => undefined}
        />
      </SettingsPageFrame>
    )
    expect(
      screen.getByRole('tab', { name: 'Backup settings' })
    ).toHaveAttribute('aria-selected', 'true')
    expect(
      screen.getByRole('tab', { name: 'Cloud backup history' })
    ).toHaveAttribute('aria-selected', 'false')
    expect(
      screen.queryByRole('region', { name: 'Cloud backup history' })
    ).not.toBeInTheDocument()
    expect(screen.getByLabelText('R2 Account ID')).toBeVisible()
    client.clear()
  }
)

it('clears previous connection results and uses the saved revision when the local status is still stale', async () => {
  const saved = { ...config, bucket: 'saved-bucket', revision: 2 }
  const put = vi
    .spyOn(api, 'put')
    .mockResolvedValue({ data: { success: true, data: saved } })
  vi.spyOn(api, 'post').mockResolvedValue({ data: { success: true } })
  const client = await renderBackupView(
    <SettingsPageFrame title='Database backup'>
      <BackupWorkspaceFixture config={config} onSaved={async () => undefined} />
    </SettingsPageFrame>
  )
  const user = userEvent.setup()
  const settings = screen.getByRole('tab', { name: 'Backup settings' })
  await user.click(settings)
  const bucket = screen.getByLabelText('Bucket name')
  await user.clear(bucket)
  await user.type(bucket, 'draft-bucket')
  const secret = screen.getByLabelText('R2 Secret Access Key')
  await user.type(secret, 'draft-test-secret')
  await user.click(screen.getByRole('button', { name: 'Test connection' }))
  const result = await screen.findByText(
    'List, write, read and delete checks passed. The test object was removed.'
  )
  await user.click(screen.getByRole('button', { name: 'Save backup settings' }))
  await waitFor(() => expect(bucket).toHaveValue('saved-bucket'))
  expect(settings).toHaveAttribute('aria-selected', 'true')
  expect(result).not.toBeInTheDocument()
  expect(secret).toHaveValue('')
  // The form stays mounted after saving. Its request body must also leave
  // the shared mutation cache where diagnostics can inspect completed work.
  await waitFor(() =>
    expect(
      client
        .getMutationCache()
        .getAll()
        .map((entry) => entry.state.variables)
    ).not.toContainEqual(
      expect.objectContaining({
        secret_access_key: 'draft-test-secret',
      })
    )
  )
  expect(screen.queryByText('Unsaved changes')).not.toBeInTheDocument()
  await user.type(screen.getByLabelText('R2 maximum retention (days)'), '2')
  await user.click(screen.getByRole('button', { name: 'Save backup settings' }))
  await waitFor(() =>
    expect(put).toHaveBeenLastCalledWith(
      '/api/database-backup/config',
      expect.objectContaining({ revision: 2, retention_days: 2 })
    )
  )
  client.clear()
})

it.each(['0', '-1', '1.5', '1e2', '365001'])(
  'rejects retention %s without sending configuration',
  (retention) => {
    expect(
      backupConfigSchema.safeParse({
        ...backupFormDefaults(config),
        retention_days: retention,
      }).success
    ).toBe(false)
  }
)

it('accepts the server interval limit and preserves whole-second legacy intervals', () => {
  for (const seconds of [60, 115, 366 * 24 * 3600]) {
    const saved = { ...config, interval_seconds: seconds }
    const values = backupConfigSchema.parse(backupFormDefaults(saved))
    expect(backupConfigInput(values, saved).interval_seconds).toBe(seconds)
  }
  expect(
    backupConfigSchema.safeParse({
      ...backupFormDefaults(config),
      interval_hours: '8784.01',
    }).success
  ).toBe(false)
})

it.each(['/root', 'prefix//backup', 'prefix/..', 'prefix/', '测'.repeat(171)])(
  'rejects a prefix outside the persisted backup namespace: %s',
  (prefix) => {
    expect(
      backupConfigSchema.safeParse({ ...backupFormDefaults(config), prefix })
        .success
    ).toBe(false)
  }
)

it('preserves a blank retention policy, the saved time zone and integer byte budget', () => {
  const values = backupConfigSchema.parse(backupFormDefaults(config))
  expect(backupConfigInput(values, config)).toMatchObject({
    retention_days: null,
    enabled: false,
    schedule_enabled: false,
    secret_access_key: '',
    timezone: 'Asia/Shanghai',
    capacity_bytes: 10737418240,
    interval_seconds: 21600,
  })
  expect(
    backupConfigSchema.safeParse({
      ...values,
      capacity_gib: '8388608',
    }).success
  ).toBe(false)
  expect(
    backupConfigSchema.safeParse({ ...values, timezone: 'Unknown/Zone' })
      .success
  ).toBe(false)
})

it.each([
  ['10', 10737418240],
  ['1.5', 1610612736],
  ['0.1', 107374182],
])('converts %s GiB to the integer byte budget %i', (capacity, bytes) => {
  const values = backupConfigSchema.parse({
    ...backupFormDefaults(config),
    capacity_gib: capacity,
  })
  expect(backupConfigInput(values, config).capacity_bytes).toBe(bytes)
})

it.each([1, 123456789, Number.MAX_SAFE_INTEGER])(
  'preserves an existing %i-byte limit when saving the GiB form unchanged',
  (bytes) => {
    const existing = { ...config, capacity_bytes: bytes }
    const values = backupConfigSchema.parse(backupFormDefaults(existing))
    expect(backupConfigInput(values, existing).capacity_bytes).toBe(bytes)
  }
)

it.each(['0', '-1', 'NaN', 'Infinity', '0.00000000001', '8388608'])(
  'rejects an invalid GiB budget %s before saving',
  (capacity) => {
    expect(
      backupConfigSchema.safeParse({
        ...backupFormDefaults(config),
        capacity_gib: capacity,
      }).success
    ).toBe(false)
  }
)

it('starts the first configuration in the browser time zone and preserves later edits', () => {
  expect(
    backupFormDefaults({ ...config, revision: 0, timezone: 'UTC' }).timezone
  ).toBe(Intl.DateTimeFormat().resolvedOptions().timeZone)
  expect(
    backupFormDefaults({ ...config, revision: 2, timezone: 'Pacific/Auckland' })
      .timezone
  ).toBe('Pacific/Auckland')
})

it.each(['', 'eu', 'us', 'fedramp'] as const)(
  'normalizes an official %s endpoint and gives its jurisdiction priority',
  (jurisdiction) => {
    const suffix = jurisdiction ? `.${jurisdiction}` : ''
    const endpoint = `https://${config.account_id}${suffix}.r2.cloudflarestorage.com`
    expect(parseR2AccountInput(` ${endpoint}/ `)).toEqual({
      accountID: config.account_id,
      jurisdiction,
    })
    const values = backupConfigSchema.parse({
      ...backupFormDefaults(config),
      account_id: endpoint,
      jurisdiction: 'eu',
    })
    expect(backupConfigInput(values, config)).toMatchObject({
      account_id: config.account_id,
      jurisdiction,
    })
  }
)

it('normalizes a raw account ID without changing the selected jurisdiction', () => {
  const accountID = ` ${config.account_id.toUpperCase()} `
  expect(parseR2AccountInput(accountID)).toEqual({
    accountID: config.account_id,
    jurisdiction: '',
  })
  const values = backupConfigSchema.parse({
    ...backupFormDefaults(config),
    account_id: accountID,
    jurisdiction: 'us',
  })
  expect(backupConfigInput(values, config)).toMatchObject({
    account_id: config.account_id,
    jurisdiction: 'us',
  })
})

it.each([
  `http://${config.account_id}.r2.cloudflarestorage.com`,
  `https://user:secret@${config.account_id}.r2.cloudflarestorage.com`,
  `https://${config.account_id}.r2.cloudflarestorage.com:443`,
  `https://${config.account_id}.r2.cloudflarestorage.com/bucket/..`,
  `https://${config.account_id}.r2.cloudflarestorage.com?token=secret`,
  `https://${config.account_id}.r2.cloudflarestorage.com#secret`,
  `https://${config.account_id}.r2.cloudflarestorage.com.evil.example`,
  `https://${config.account_id}.unknown.r2.cloudflarestorage.com`,
  'not-an-account-id',
])(
  'rejects a non-root or untrusted endpoint without echoing it: %s',
  (input) => {
    expect(parseR2AccountInput(input)).toBeNull()
    const result = backupConfigSchema.safeParse({
      ...backupFormDefaults(config),
      account_id: input,
    })
    expect(result.success).toBe(false)
    if (!result.success) {
      expect(result.error.issues).toEqual([
        expect.objectContaining({
          path: ['account_id'],
          message:
            'Enter a 32-character Account ID or an official R2 HTTPS endpoint.',
        }),
      ])
    }
  }
)

it('blocks an invalid account field when disabled but still saves empty connection settings', async () => {
  const put = vi.spyOn(api, 'put').mockResolvedValue({
    data: { success: true, data: { ...config, revision: 2 } },
  })
  const client = await renderBackupView(
    <SettingsPageFrame title='Database backup'>
      <BackupWorkspaceFixture
        config={{
          ...config,
          account_id: 'https://invalid.example',
          bucket: '',
          access_key_id: '',
          secret_configured: false,
        }}
        onSaved={async () => undefined}
      />
    </SettingsPageFrame>
  )
  const user = userEvent.setup()
  const account = screen.getByLabelText('R2 Account ID')
  await user.click(screen.getByRole('button', { name: 'Save backup settings' }))
  expect(
    await screen.findByText(
      'Enter a 32-character Account ID or an official R2 HTTPS endpoint.'
    )
  ).toBeVisible()
  expect(account).toHaveFocus()
  expect(put).not.toHaveBeenCalled()
  await user.clear(account)
  await user.click(screen.getByRole('button', { name: 'Save backup settings' }))
  await waitFor(() =>
    expect(put).toHaveBeenCalledWith(
      '/api/database-backup/config',
      expect.objectContaining({
        enabled: false,
        account_id: '',
        bucket: '',
        access_key_id: '',
        secret_access_key: '',
      })
    )
  )
  client.clear()
})

it('focuses each missing connection field before testing and ignores invalid backup policies', async () => {
  const post = vi
    .spyOn(api, 'post')
    .mockResolvedValue({ data: { success: true } })
  const client = await renderBackupView(
    <SettingsPageFrame title='Database backup'>
      <BackupWorkspaceFixture
        config={{
          ...config,
          account_id: '',
          bucket: '',
          prefix: '',
          access_key_id: '',
          secret_configured: false,
        }}
        onSaved={async () => undefined}
      />
    </SettingsPageFrame>
  )
  const user = userEvent.setup()
  await user.clear(screen.getByLabelText('R2 capacity limit (GiB)'))
  await user.type(screen.getByLabelText('R2 maximum retention (days)'), '0')
  const fields = [
    [
      'R2 Account ID',
      `https://${config.account_id}.us.r2.cloudflarestorage.com`,
    ],
    ['Bucket name', 'existing-bucket'],
    ['Deployment backup prefix', 'new-api/connection-test'],
    ['R2 Access Key ID', 'new-access-key'],
    ['R2 Secret Access Key', 'new-secret'],
  ] as const
  for (const [label, value] of fields) {
    await user.click(screen.getByRole('button', { name: 'Test connection' }))
    const field = screen.getByLabelText(label)
    expect(field).toHaveFocus()
    expect(field).toHaveAttribute('aria-invalid', 'true')
    expect(post).not.toHaveBeenCalled()
    await user.type(field, value)
  }
  await user.click(screen.getByRole('button', { name: 'Test connection' }))
  await waitFor(() =>
    expect(post).toHaveBeenCalledWith('/api/database-backup/test-connection', {
      account_id: config.account_id,
      jurisdiction: 'us',
      bucket: 'existing-bucket',
      prefix: 'new-api/connection-test',
      access_key_id: 'new-access-key',
      secret_access_key: 'new-secret',
      revision: config.revision,
    })
  )
  client.clear()
})

it('lists buckets with account credentials even while the bucket and prefix drafts are invalid', async () => {
  const post = vi.spyOn(api, 'post').mockResolvedValue({
    data: {
      success: true,
      data: { buckets: ['existing-bucket'], manual_entry_required: false },
    },
  })
  const client = await renderBackupView(
    <SettingsPageFrame title='Database backup'>
      <BackupWorkspaceFixture
        config={{ ...config, account_id: '', bucket: '', prefix: '' }}
        onSaved={async () => undefined}
      />
    </SettingsPageFrame>
  )
  const user = userEvent.setup()
  await user.clear(screen.getByLabelText('R2 capacity limit (GiB)'))
  await user.click(
    screen.getByRole('button', { name: 'List existing buckets' })
  )
  expect(screen.getByLabelText('R2 Account ID')).toHaveFocus()
  expect(post).not.toHaveBeenCalled()
  await user.type(screen.getByLabelText('R2 Account ID'), config.account_id)
  await user.type(screen.getByLabelText('Bucket name'), 'unfinished!')
  await user.type(screen.getByLabelText('Deployment backup prefix'), 'draft//')
  await user.click(
    screen.getByRole('button', { name: 'List existing buckets' })
  )
  await waitFor(() =>
    expect(post).toHaveBeenCalledWith('/api/database-backup/buckets', {
      account_id: config.account_id,
      jurisdiction: config.jurisdiction,
      access_key_id: config.access_key_id,
      secret_access_key: '',
      revision: config.revision,
    })
  )
  const picker = screen.getByRole('combobox', {
    name: 'Choose an existing bucket',
  })
  const connection = screen.getByRole('group', { name: 'Connection settings' })
  const grid = connection.querySelector(
    '[data-settings-form-span="full"]'
  ) as HTMLElement
  expect(grid.children).toHaveLength(6)
  expect(grid.children[4]).toContainElement(
    screen.getByLabelText('Bucket name')
  )
  expect(grid.children[4]).toContainElement(picker)
  expect(grid.children[5]).toContainElement(
    screen.getByLabelText('Deployment backup prefix')
  )
  await user.selectOptions(picker, 'existing-bucket')
  expect(screen.getByLabelText('Bucket name')).toHaveValue('existing-bucket')
  client.clear()
})

it('requires a new secret before enabling an unconfigured connection', async () => {
  const put = vi.spyOn(api, 'put').mockResolvedValue({
    data: { success: true, data: { ...config, revision: 2 } },
  })
  const client = await renderBackupView(
    <SettingsPageFrame title='Database backup'>
      <BackupWorkspaceFixture
        config={{ ...config, secret_configured: false }}
        onSaved={async () => undefined}
      />
    </SettingsPageFrame>
  )
  const user = userEvent.setup()
  const settings = screen.getByRole('tab', { name: 'Backup settings' })
  expect(settings).toHaveAttribute('aria-selected', 'true')
  await user.click(screen.getByRole('tab', { name: 'Backup logs' }))
  expect(settings).toHaveAttribute('aria-selected', 'false')
  await user.click(screen.getByRole('switch', { name: 'Enable R2 backups' }))
  await user.click(screen.getByRole('button', { name: 'Save backup settings' }))
  expect(await screen.findByText('This field is required.')).toBeVisible()
  expect(settings).toHaveAttribute('aria-selected', 'true')
  expect(screen.getByLabelText('R2 Secret Access Key')).toHaveFocus()
  expect(put).not.toHaveBeenCalled()
  client.clear()
})

it('rejects a whitespace secret for saving and connection actions even when a secret is configured', async () => {
  const post = vi
    .spyOn(api, 'post')
    .mockResolvedValue({ data: { success: true, data: { buckets: [] } } })
  const put = vi.spyOn(api, 'put').mockResolvedValue({
    data: { success: true, data: { ...config, revision: 2 } },
  })
  const client = await renderBackupView(
    <SettingsPageFrame title='Database backup'>
      <BackupWorkspaceFixture config={config} onSaved={async () => undefined} />
    </SettingsPageFrame>
  )
  const user = userEvent.setup()
  await user.click(screen.getByRole('tab', { name: 'Backup settings' }))
  const secret = screen.getByLabelText('R2 Secret Access Key')
  await user.type(secret, '   ')
  for (const name of [
    'Test connection',
    'List existing buckets',
    'Save backup settings',
  ]) {
    await user.click(screen.getByRole('button', { name }))
    expect(await screen.findByText('This field is required.')).toBeVisible()
    expect(secret).toHaveFocus()
    expect(post).not.toHaveBeenCalled()
    expect(put).not.toHaveBeenCalled()
  }
  client.clear()
})

it('shows incomplete connection settings in the default tab without endpoint previews or credential help', async () => {
  const post = vi.spyOn(api, 'post')
  const client = await renderBackupView(
    <SettingsPageFrame title='Database backup'>
      <BackupWorkspaceFixture
        config={{ ...config, secret_configured: false }}
        onSaved={async () => undefined}
      />
    </SettingsPageFrame>
  )
  expect(screen.getByRole('tab', { name: 'Backup settings' })).toHaveAttribute(
    'aria-selected',
    'true'
  )
  expect(screen.getByRole('tablist')).toHaveAttribute('data-variant', 'line')
  for (const name of ['Connection settings', 'Backup limits and schedule']) {
    const group = screen.getByRole('group', { name })
    expect(group.querySelector('legend')).toBeVisible()
    expect(group).toHaveClass('min-w-0')
    expect(group).not.toHaveClass('lg:pl-56')
    expect(group.querySelector('legend')).not.toHaveClass('lg:absolute')
    const card = group.parentElement
    expect(card).toHaveClass(
      'xl:grid-rows-subgrid',
      'xl:row-span-5',
      'sm:[&_label]:min-h-[2lh]'
    )
    expect(card?.parentElement).toHaveClass(
      'grid',
      'grid-cols-1',
      'xl:grid-cols-[minmax(0,3fr)_minmax(0,2fr)]'
    )
    expect(group.querySelector('[data-settings-form-span="full"]')).toHaveClass(
      'items-start',
      'sm:grid-cols-2',
      'xl:grid-rows-subgrid'
    )
  }
  const account = within(
    screen.getByRole('group', { name: 'Connection settings' })
  )
  const orderedLabels = [
    [
      'R2 Account ID',
      'Bucket jurisdiction',
      'R2 Access Key ID',
      'R2 Secret Access Key',
      'Bucket name',
      'Deployment backup prefix',
    ],
    [
      'Backup interval (hours)',
      'Maximum uploads per day',
      'R2 capacity limit (GiB)',
      'R2 maximum retention (days)',
      'Quota settlement time zone',
    ],
  ]
  for (const labels of orderedLabels) {
    for (let index = 1; index < labels.length; index++) {
      expect(
        screen
          .getByLabelText(labels[index - 1])
          .compareDocumentPosition(screen.getByLabelText(labels[index])) &
          Node.DOCUMENT_POSITION_FOLLOWING
      ).not.toBe(0)
    }
  }
  const connectionHeader = screen
    .getByRole('group', { name: 'Connection settings' })
    .querySelector('legend') as HTMLElement
  expect(connectionHeader).toHaveClass('flex-wrap', 'justify-between')
  for (const name of ['Test connection', 'List existing buckets']) {
    const action = within(connectionHeader).getByRole('button', { name })
    expect(action).toHaveAttribute('type', 'button')
    expect(
      action.compareDocumentPosition(account.getByLabelText('R2 Account ID')) &
        Node.DOCUMENT_POSITION_FOLLOWING
    ).not.toBe(0)
  }
  expect(account.getByLabelText('R2 Account ID')).toHaveAccessibleDescription(
    /Pasting an endpoint also fills in the jurisdiction/
  )
  expect(
    account.getByLabelText('Deployment backup prefix')
  ).toHaveAccessibleDescription(/original prefix/)
  expect(account.getByLabelText('R2 Access Key ID')).toBeVisible()
  const secret = account.getByLabelText('R2 Secret Access Key')
  expect(secret).toHaveAttribute('type', 'password')
  expect(account.getByLabelText('R2 Account ID')).toHaveClass('h-9')
  expect(account.getByLabelText('R2 Access Key ID')).toHaveClass('h-9')
  expect(secret.parentElement).toHaveClass('[&_input]:h-9', '[&_input]:pe-9')
  expect(
    screen
      .getByLabelText('Quota settlement time zone')
      .closest('[data-settings-form-span]')
  ).toHaveClass('sm:col-span-2')
  expect(account.getByRole('status')).toHaveTextContent('Not configured')
  expect(
    within(
      screen.getByRole('group', { name: 'Backup limits and schedule' })
    ).getByLabelText('R2 capacity limit (GiB)')
  ).toBeVisible()
  expect(
    screen.queryByRole('button', { name: 'Where to find R2 credentials' })
  ).not.toBeInTheDocument()
  expect(
    screen.queryByRole('link', { name: 'Cloudflare setup guide' })
  ).not.toBeInTheDocument()
  expect(screen.queryByText('S3 endpoint')).not.toBeInTheDocument()
  expect(
    screen.queryByText(`https://${config.account_id}.r2.cloudflarestorage.com`)
  ).not.toBeInTheDocument()
  expect(screen.getByRole('button', { name: 'Test connection' })).toBeEnabled()
  expect(
    screen.getByRole('button', { name: 'List existing buckets' })
  ).toBeEnabled()
  const user = userEvent.setup()
  await user.type(secret, 'new-secret')
  expect(account.getByRole('status')).toHaveTextContent(
    'New secret entered; save settings to store it.'
  )
  expect(account.queryByText('Not configured')).not.toBeInTheDocument()
  expect(post).not.toHaveBeenCalled()
  client.clear()
})

it('toggles the entered secret without retrieving stored credentials or submitting the form', async () => {
  const post = vi.spyOn(api, 'post')
  const put = vi.spyOn(api, 'put')
  const client = await renderBackupView(
    <SettingsPageFrame title='Database backup'>
      <BackupWorkspaceFixture config={config} onSaved={async () => undefined} />
    </SettingsPageFrame>
  )
  const user = userEvent.setup()
  await user.click(screen.getByRole('tab', { name: 'Backup settings' }))
  const secret = screen.getByLabelText('R2 Secret Access Key')
  expect(secret).toHaveAttribute('type', 'password')
  await user.click(screen.getByRole('button', { name: 'Show password' }))
  expect(secret).toHaveValue('')
  await user.type(secret, 'test-secret-to-check')
  expect(secret).toHaveAttribute('type', 'text')
  expect(secret).toHaveValue('test-secret-to-check')
  await user.tab()
  const hide = screen.getByRole('button', { name: 'Hide password' })
  expect(hide).toHaveFocus()
  await user.keyboard(' ')
  expect(secret).toHaveAttribute('type', 'password')
  expect(secret).toHaveValue('test-secret-to-check')
  expect(post).not.toHaveBeenCalled()
  expect(put).not.toHaveBeenCalled()
  client.clear()
})

it('extracts the pasted endpoint on blur while leaving the master switch off', async () => {
  const post = vi.spyOn(api, 'post')
  const put = vi.spyOn(api, 'put')
  const client = await renderBackupView(
    <SettingsPageFrame title='Database backup'>
      <BackupWorkspaceFixture config={config} onSaved={async () => undefined} />
    </SettingsPageFrame>
  )
  const user = userEvent.setup()
  await user.click(screen.getByRole('tab', { name: 'Backup settings' }))
  const account = screen.getByLabelText('R2 Account ID')
  await user.clear(account)
  await user.type(
    account,
    `https://${config.account_id}.us.r2.cloudflarestorage.com`
  )
  await user.tab()
  expect(account).toHaveValue(config.account_id)
  expect(
    screen.getByRole('combobox', { name: 'Bucket jurisdiction' })
  ).toHaveValue('us')
  expect(
    screen.getByRole('switch', { name: 'Enable R2 backups' })
  ).not.toBeChecked()
  expect(post).not.toHaveBeenCalled()
  expect(put).not.toHaveBeenCalled()
  client.clear()
})

it('saves credentials with the master switch off and keeps an existing secret when left blank', async () => {
  const post = vi
    .spyOn(api, 'post')
    .mockResolvedValue({ data: { success: true } })
  const put = vi.spyOn(api, 'put').mockResolvedValue({
    data: { success: true, data: { ...config, revision: 2 } },
  })
  const saved = vi.fn().mockResolvedValue(undefined)
  const client = await renderBackupView(
    <SettingsPageFrame title='Database backup'>
      <BackupWorkspaceFixture config={config} onSaved={saved} />
    </SettingsPageFrame>
  )
  const user = userEvent.setup()
  await user.click(screen.getByRole('tab', { name: 'Backup settings' }))
  expect(
    screen.getByRole('switch', { name: 'Enable R2 backups' })
  ).not.toBeChecked()
  expect(screen.getByLabelText('R2 Secret Access Key')).toHaveValue('')
  expect(screen.getByLabelText('R2 capacity limit (GiB)')).toHaveValue('10')
  await user.clear(screen.getByLabelText('R2 capacity limit (GiB)'))
  await user.type(screen.getByLabelText('R2 capacity limit (GiB)'), '1.5')
  await user.clear(screen.getByLabelText('Bucket name'))
  await user.type(screen.getByLabelText('Bucket name'), 'new-existing-bucket')
  await user.click(screen.getByRole('button', { name: 'Save backup settings' }))
  await waitFor(() =>
    expect(put).toHaveBeenCalledWith(
      '/api/database-backup/config',
      expect.objectContaining({
        enabled: false,
        schedule_enabled: false,
        secret_access_key: '',
        bucket: 'new-existing-bucket',
        capacity_bytes: 1610612736,
      })
    )
  )
  expect(post).not.toHaveBeenCalled()
  client.clear()
})

it('keeps manual scheduling when the R2 switch is enabled and expiration cleanup is configured', async () => {
  const post = vi.spyOn(api, 'post')
  const put = vi.spyOn(api, 'put').mockResolvedValue({
    data: { success: true, data: { ...config, revision: 2 } },
  })
  const client = await renderBackupView(
    <SettingsPageFrame title='Database backup'>
      <BackupWorkspaceFixture config={config} onSaved={async () => undefined} />
    </SettingsPageFrame>
  )
  const user = userEvent.setup()
  const toggle = screen.getByRole('switch', { name: 'Enable R2 backups' })
  expect(toggle).not.toBeChecked()
  expect(put).not.toHaveBeenCalled()
  await user.click(screen.getByRole('tab', { name: 'Backup settings' }))
  await user.type(screen.getByLabelText('R2 maximum retention (days)'), '7')
  await user.click(toggle)
  expect(toggle).toBeChecked()
  expect(put).not.toHaveBeenCalled()
  await user.click(screen.getByRole('button', { name: 'Save backup settings' }))
  await waitFor(() =>
    expect(put).toHaveBeenCalledWith(
      '/api/database-backup/config',
      expect.objectContaining({
        enabled: true,
        schedule_enabled: false,
        retention_days: 7,
        interval_seconds: 21600,
      })
    )
  )
  expect(post).not.toHaveBeenCalled()
  client.clear()
})

it('schedules fixed intervals only after selecting the schedule mode explicitly', async () => {
  const put = vi.spyOn(api, 'put').mockResolvedValue({
    data: {
      success: true,
      data: { ...config, schedule_enabled: true, revision: 2 },
    },
  })
  const client = await renderBackupView(
    <SettingsPageFrame title='Database backup'>
      <BackupWorkspaceFixture config={config} onSaved={async () => undefined} />
    </SettingsPageFrame>
  )
  const user = userEvent.setup()
  await user.click(screen.getByRole('tab', { name: 'Backup settings' }))
  await user.selectOptions(
    screen.getByRole('combobox', { name: 'Backup schedule' }),
    'interval'
  )
  await user.click(screen.getByRole('button', { name: 'Save backup settings' }))
  await waitFor(() =>
    expect(put).toHaveBeenCalledExactlyOnceWith(
      '/api/database-backup/config',
      expect.objectContaining({
        enabled: false,
        schedule_enabled: true,
        interval_seconds: 21600,
      })
    )
  )
  client.clear()
})

it('preserves a legacy manual-only schedule when saving another field without touching the switch', async () => {
  const post = vi.spyOn(api, 'post')
  const put = vi.spyOn(api, 'put').mockResolvedValue({
    data: { success: true, data: { ...config, revision: 2 } },
  })
  const client = await renderBackupView(
    <SettingsPageFrame title='Database backup'>
      <BackupWorkspaceFixture
        config={{ ...config, enabled: true, schedule_enabled: false }}
        onSaved={async () => undefined}
      />
    </SettingsPageFrame>
  )
  const user = userEvent.setup()
  expect(
    screen.getByRole('switch', { name: 'Enable R2 backups' })
  ).toBeChecked()
  expect(put).not.toHaveBeenCalled()
  await user.click(screen.getByRole('tab', { name: 'Backup settings' }))
  const interval = screen.getByLabelText('Backup interval (hours)')
  await user.clear(interval)
  await user.type(interval, '12')
  await user.click(screen.getByRole('button', { name: 'Save backup settings' }))
  await waitFor(() =>
    expect(put).toHaveBeenCalledWith(
      '/api/database-backup/config',
      expect.objectContaining({
        enabled: true,
        schedule_enabled: false,
        interval_seconds: 43200,
      })
    )
  )
  expect(post).not.toHaveBeenCalled()
  client.clear()
})

it('tests unsaved connection fields only on request and supports single-bucket credentials', async () => {
  const post = vi.spyOn(api, 'post').mockImplementation(async (url) => ({
    data: {
      success: true,
      data: url.endsWith('/buckets')
        ? { buckets: [], manual_entry_required: true }
        : { message: 'R2 connection verified' },
    },
  }))
  const client = await renderBackupView(
    <SettingsPageFrame title='Database backup'>
      <BackupWorkspaceFixture config={config} onSaved={async () => undefined} />
    </SettingsPageFrame>
  )
  const user = userEvent.setup()
  await user.click(screen.getByRole('tab', { name: 'Backup settings' }))
  expect(post).not.toHaveBeenCalled()
  await user.type(screen.getByLabelText('R2 Secret Access Key'), 'new-secret')
  await user.click(
    screen.getByRole('button', { name: 'List existing buckets' })
  )
  expect(
    await screen.findByText(
      'Bucket listing is unavailable. Enter the bucket name and test its object permissions directly.'
    )
  ).toBeVisible()
  await user.click(screen.getByRole('button', { name: 'Test connection' }))
  await waitFor(() =>
    expect(post).toHaveBeenCalledWith(
      '/api/database-backup/test-connection',
      expect.objectContaining({
        secret_access_key: 'new-secret',
        revision: config.revision,
      })
    )
  )
  expect(
    await screen.findByText(
      'List, write, read and delete checks passed. The test object was removed.'
    )
  ).toBeVisible()
  client.clear()
})

it('locks inputs during a pending save and preserves the draft for a failed-save retry', async () => {
  let rejectSave!: (reason: Error) => void
  const pending = new Promise((_, reject) => {
    rejectSave = reject
  })
  const put = vi
    .spyOn(api, 'put')
    .mockReturnValueOnce(pending)
    .mockResolvedValueOnce({
      data: {
        success: true,
        data: { ...config, revision: 2, bucket: 'draft-bucket' },
      },
    })
  const client = await renderBackupView(
    <SettingsPageFrame title='Database backup'>
      <BackupWorkspaceFixture config={config} onSaved={async () => undefined} />
    </SettingsPageFrame>
  )
  const user = userEvent.setup()
  await user.click(screen.getByRole('tab', { name: 'Backup settings' }))
  const bucket = screen.getByLabelText('Bucket name')
  await user.clear(bucket)
  await user.type(bucket, 'draft-bucket')
  await user.dblClick(
    screen.getByRole('button', { name: 'Save backup settings' })
  )
  expect(put).toHaveBeenCalledOnce()
  expect(bucket).toBeDisabled()
  expect(
    screen.getByRole('switch', { name: 'Enable R2 backups' })
  ).toHaveAttribute('aria-disabled', 'true')
  await act(async () => rejectSave(new Error('Save failed')))
  await waitFor(() => expect(bucket).toBeEnabled())
  expect(bucket).toHaveValue('draft-bucket')
  expect(screen.getByText('Unsaved changes')).toBeVisible()
  await user.click(screen.getByRole('button', { name: 'Save backup settings' }))
  await waitFor(() =>
    expect(screen.queryByText('Unsaved changes')).not.toBeInTheDocument()
  )
  expect(put).toHaveBeenCalledTimes(2)
  client.clear()
})

it('clears a successful connection check when the bucket changes', async () => {
  vi.spyOn(api, 'post').mockResolvedValue({ data: { success: true } })
  const client = await renderBackupView(
    <SettingsPageFrame title='Database backup'>
      <BackupWorkspaceFixture config={config} onSaved={async () => undefined} />
    </SettingsPageFrame>
  )
  const user = userEvent.setup()
  await user.click(screen.getByRole('tab', { name: 'Backup settings' }))
  await user.click(screen.getByRole('button', { name: 'Test connection' }))
  expect(
    await screen.findByText(
      'List, write, read and delete checks passed. The test object was removed.'
    )
  ).toBeVisible()
  await user.type(screen.getByLabelText('Bucket name'), '-changed')
  expect(
    screen.queryByText(
      'List, write, read and delete checks passed. The test object was removed.'
    )
  ).not.toBeInTheDocument()
  client.clear()
})

it.each(['List existing buckets', 'Test connection'])(
  'reloads a rejected revision after %s and keeps the draft for explicit review',
  async (action) => {
    const updated = { ...config, revision: 2, bucket: 'other-bucket' }
    vi.spyOn(api, 'get')
      .mockResolvedValueOnce({ data: { success: true, data: status } })
      .mockResolvedValue({
        data: { success: true, data: { ...status, config: updated } },
      })
    const post = vi
      .spyOn(api, 'post')
      .mockRejectedValueOnce({
        response: {
          status: 400,
          data: {
            message_key: 'Backup configuration changed; refresh before saving',
          },
        },
      })
      .mockResolvedValue({ data: { success: true, data: { buckets: [] } } })
    const client = await renderBackupView(<DatabaseBackupPage />)
    const user = userEvent.setup()
    await user.click(
      await screen.findByRole('tab', { name: 'Backup settings' })
    )
    const secret = screen.getByLabelText('R2 Secret Access Key')
    await user.type(secret, 'unsaved-test-value')
    const button = screen.getByRole('button', { name: action })
    await user.click(button)
    const review = await screen.findByRole('button', {
      name: 'Review latest settings',
    })
    expect(button).toBeDisabled()
    expect(post).toHaveBeenCalledTimes(1)
    await user.click(review)
    expect(secret).toHaveValue('unsaved-test-value')
    expect(screen.getByLabelText('Bucket name')).toHaveValue(updated.bucket)
    await user.click(button)
    expect(post).toHaveBeenLastCalledWith(
      expect.any(String),
      expect.objectContaining({
        revision: 2,
        secret_access_key: 'unsaved-test-value',
      })
    )
    client.clear()
  }
)

it('returns to and focuses the quota timezone field when the server rejects a browser-accepted zone', async () => {
  const put = vi.spyOn(api, 'put').mockRejectedValueOnce({
    response: {
      status: 400,
      data: { message_key: 'A valid IANA quota timezone is required' },
    },
  })
  const client = await renderBackupView(
    <SettingsPageFrame title='Database backup'>
      <BackupWorkspaceFixture config={config} onSaved={async () => undefined} />
    </SettingsPageFrame>
  )
  const user = userEvent.setup()
  const settings = screen.getByRole('tab', { name: 'Backup settings' })
  await user.click(settings)
  const zone = screen.getByLabelText('Quota settlement time zone')
  await user.clear(zone)
  await user.type(zone, 'america/chicago')
  const retention = screen.getByLabelText('R2 maximum retention (days)')
  await user.type(retention, '7')
  await user.click(screen.getByRole('tab', { name: 'Cloud backup history' }))
  await user.click(screen.getByRole('button', { name: 'Save backup settings' }))
  await waitFor(() => expect(put).toHaveBeenCalledOnce())
  await waitFor(() => expect(zone).toHaveFocus())
  expect(settings).toHaveAttribute('aria-selected', 'true')
  expect(zone).toHaveAttribute('aria-invalid', 'true')
  expect(zone).toHaveAccessibleDescription(
    /A valid IANA quota timezone is required/
  )
  expect(zone).toHaveValue('america/chicago')
  expect(retention).toHaveValue('7')
  client.clear()
})

it('marks invalid retention as inaccessible to saving and preserves the server connection failure', async () => {
  vi.spyOn(api, 'post').mockRejectedValue(
    new Error('Cannot reach the R2 endpoint')
  )
  const put = vi.spyOn(api, 'put')
  const client = await renderBackupView(
    <SettingsPageFrame title='Database backup'>
      <BackupWorkspaceFixture config={config} onSaved={async () => undefined} />
    </SettingsPageFrame>
  )
  const user = userEvent.setup()
  const settings = screen.getByRole('tab', { name: 'Backup settings' })
  await user.click(settings)
  await user.type(screen.getByLabelText('R2 maximum retention (days)'), '0')
  await user.click(screen.getByRole('tab', { name: 'Backup logs' }))
  expect(settings).toHaveAttribute('aria-selected', 'false')
  await user.click(screen.getByRole('button', { name: 'Save backup settings' }))
  expect(
    await screen.findByText('Enter a positive whole number.')
  ).toBeVisible()
  expect(settings).toHaveAttribute('aria-selected', 'true')
  expect(screen.getByLabelText('R2 maximum retention (days)')).toHaveFocus()
  expect(screen.getByLabelText('R2 maximum retention (days)')).toHaveAttribute(
    'aria-invalid',
    'true'
  )
  expect(put).not.toHaveBeenCalled()
  await user.click(screen.getByRole('button', { name: 'Test connection' }))
  expect(await screen.findByRole('alert')).toHaveTextContent(
    'Cannot reach the R2 endpoint'
  )
  client.clear()
})
