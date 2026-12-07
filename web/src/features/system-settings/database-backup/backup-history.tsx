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
import { RotateLeft01Icon } from '@hugeicons/core-free-icons'
import { HugeiconsIcon } from '@hugeicons/react'
import { memo } from 'react'
import { useTranslation } from 'react-i18next'

import { TimestampCell } from '@/components/activity-time-cell'
import {
  StaticDataTable,
  staticDataTableClassNames,
  type StaticDataTableColumn,
} from '@/components/data-table'
import { EmptyState } from '@/components/empty-state'
import { StatusBadge } from '@/components/status-badge'
import { Button } from '@/components/ui/button'
import { toIntlLocale } from '@/i18n/languages'
import { formatBytes } from '@/lib/format'

import type { DatabaseBackup } from './types'

export const BackupHistory = memo(function BackupHistory(props: {
  backups: DatabaseBackup[]
  restoreDisabled: boolean
  onRestore: (backup: DatabaseBackup) => void
}) {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const rows = [...props.backups].sort(
    (a, b) => b.snapshot_at - a.snapshot_at || a.id.localeCompare(b.id)
  )
  const columns: StaticDataTableColumn<DatabaseBackup>[] = [
    {
      id: 'snapshot',
      header: t('Snapshot time'),
      cellClassName: 'tabular-nums',
      cell: (backup) => (
        <TimestampCell
          timestamp={backup.snapshot_at}
          format='absolute'
          justNowLabel={t('Just now')}
          className='w-[10ch] leading-4 whitespace-normal'
        />
      ),
    },
    {
      id: 'upload',
      header: t('Upload completed'),
      cellClassName: 'text-muted-foreground tabular-nums',
      cell: (backup) => (
        <TimestampCell
          timestamp={backup.uploaded_at}
          format='absolute'
          justNowLabel={t('Just now')}
          className='w-[10ch] leading-4 whitespace-normal'
        />
      ),
    },
    {
      id: 'engine',
      header: t('Database engine'),
      cell: (backup) => `${backup.engine} ${backup.database_version}`,
    },
    {
      id: 'size',
      header: t('Size'),
      className: 'text-right',
      cellClassName: 'text-right tabular-nums',
      cell: (backup) => formatBytes(backup.actual_size ?? backup.size, locale),
    },
    {
      id: 'expires',
      header: t('Expires at'),
      cellClassName: 'text-muted-foreground tabular-nums',
      cell: (backup) =>
        backup.expires_at == null ? (
          t('No expiration')
        ) : (
          <TimestampCell
            timestamp={backup.expires_at}
            format='absolute'
            justNowLabel={t('Just now')}
            className='w-[10ch] leading-4 whitespace-normal'
          />
        ),
    },
    {
      id: 'status',
      header: t('Restore status'),
      cell: (backup) => (
        <div className='flex flex-col items-start gap-1.5'>
          <StatusBadge
            variant={backup.restorable ? 'success' : 'danger'}
            type='text'
            showDot
            copyable={false}
            label={backup.restorable ? t('Recoverable') : t('Unavailable')}
          />
          {backup.reason && (
            <span
              data-table-text='secondary'
              className='text-muted-foreground max-w-64 text-xs leading-4 break-words whitespace-normal'
            >
              {t(backup.reason)}
            </span>
          )}
        </div>
      ),
    },
    {
      id: 'restore',
      header: t('Actions'),
      className:
        'sticky right-0 text-right [background-color:var(--table-header)]',
      cellClassName:
        'sticky right-0 bg-background text-right group-hover:[background-color:color-mix(in_oklch,var(--muted)_50%,var(--background))]',
      cell: (backup) => (
        <Button
          type='button'
          variant='ghost'
          size='sm'
          aria-label={t('Restore backup {{id}}', { id: backup.id })}
          disabled={props.restoreDisabled || !backup.restorable}
          onClick={() => props.onRestore(backup)}
        >
          <HugeiconsIcon
            icon={RotateLeft01Icon}
            data-icon='inline-start'
            aria-hidden='true'
          />
          {t('Restore')}
        </Button>
      ),
    },
  ]

  if (rows.length === 0) {
    return (
      <EmptyState
        className='min-h-32 py-6'
        title={t('No cloud backups discovered')}
        description={t('Save the R2 connection, then refresh to find backups.')}
      />
    )
  }
  return (
    <StaticDataTable
      className='border-border/60'
      tableClassName='min-w-192 text-xs [&_tbody>tr]:h-14 [&_td]:px-3 [&_td]:py-2 [&_td]:text-xs [&_td]:font-normal [&_th]:px-3 [&_th]:text-xs [&_th]:font-normal [&_th]:text-muted-foreground'
      headerRowClassName={staticDataTableClassNames.mutedHeaderRow}
      data={rows}
      columns={columns}
      getRowKey={(backup) => backup.id}
      tableProps={{ 'aria-label': t('Cloud backup history') }}
    />
  )
})
