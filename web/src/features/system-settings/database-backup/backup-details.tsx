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
import {
  Calendar03Icon,
  Database01Icon,
  HardDriveIcon,
  RefreshIcon,
  Upload01Icon,
} from '@hugeicons/core-free-icons'
import { HugeiconsIcon } from '@hugeicons/react'
import { useTranslation } from 'react-i18next'

import { CopyButton } from '@/components/copy-button'
import { StatusBadge } from '@/components/status-badge'
import { Button } from '@/components/ui/button'
import { toIntlLocale } from '@/i18n/languages'
import { formatBytes, formatNumber, formatTimestampToDate } from '@/lib/format'

import type { BackupAction } from './api'
import { hasR2ConnectionConfig } from './config-schema'
import { backupUploadUnavailableReason } from './task-state'
import type { BackupStatus } from './types'

export function BackupDetails(props: {
  status: BackupStatus
  busy: boolean
  onAction: (action: BackupAction) => void
}) {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const status = props.status
  const connectionReady = hasR2ConnectionConfig(status.config)
  const canRepair =
    !props.busy &&
    connectionReady &&
    (status.local !== null ||
      status.backups.some((backup) => backup.restorable))
  const unavailable =
    backupUploadUnavailableReason(status, props.busy) ??
    (!status.local?.valid ? 'Needs repair' : undefined)
  const reuploadReason = unavailable && t(unavailable)
  return (
    <div className='@container/backup-details min-w-0'>
      <div className='grid min-w-0 gap-5 py-1 @min-[54rem]/backup-details:grid-cols-[minmax(0,2fr)_minmax(0,1fr)_minmax(0,1fr)] @min-[88rem]/backup-details:grid-cols-[minmax(0,48rem)_minmax(0,1fr)_minmax(0,1fr)]'>
        <section
          className='flex min-w-0 flex-col gap-3'
          aria-label={t('Local backup copy')}
        >
          <div className='flex flex-wrap items-center justify-between gap-x-4 gap-y-2'>
            <div className='flex min-w-0 flex-wrap items-center gap-2'>
              <HugeiconsIcon
                icon={HardDriveIcon}
                size={16}
                className='text-muted-foreground'
                aria-hidden='true'
              />
              <h3 className='text-sm font-medium'>{t('Local backup copy')}</h3>
              {status.local && (
                <StatusBadge
                  variant={status.local.valid ? 'success' : 'danger'}
                  type='text'
                  copyable={false}
                  showDot
                  className='text-xs font-normal'
                  label={status.local.valid ? t('Verified') : t('Needs repair')}
                />
              )}
            </div>
            <div className='ml-auto flex flex-wrap items-center justify-end gap-2'>
              <Button
                type='button'
                variant='outline'
                size='sm'
                className='text-xs font-normal'
                disabled={!canRepair}
                onClick={() => props.onAction('local-repair')}
              >
                <HugeiconsIcon
                  icon={RefreshIcon}
                  size={14}
                  aria-hidden='true'
                />
                {t('Verify or repair local copy')}
              </Button>
              {status.local && (
                <Button
                  type='button'
                  variant='outline'
                  size='sm'
                  className='text-xs font-normal disabled:pointer-events-auto'
                  disabled={!!reuploadReason}
                  title={reuploadReason}
                  aria-description={reuploadReason}
                  onClick={() => props.onAction('local-reupload')}
                >
                  <HugeiconsIcon
                    icon={Upload01Icon}
                    size={14}
                    aria-hidden='true'
                  />
                  {t('Re-upload local backup')}
                </Button>
              )}
            </div>
          </div>
          {status.local ? (
            <>
              <p className='text-muted-foreground text-xs tabular-nums'>
                {formatTimestampToDate(status.local.snapshot_at)} ·{' '}
                {formatBytes(status.local.size, locale)}
              </p>
              <div className='flex w-fit max-w-full min-w-0 items-start gap-2'>
                <code className='text-muted-foreground min-w-0 flex-1 text-xs leading-relaxed break-all'>
                  {status.local.path}
                </code>
                <CopyButton
                  value={status.local.path}
                  className='size-6'
                  aria-label={t('Copy local backup path')}
                />
              </div>
            </>
          ) : (
            <p className='text-muted-foreground text-xs'>
              {t('No local backup copy is available.')}
            </p>
          )}
        </section>
        <section
          className='border-border/60 flex min-w-0 flex-col gap-3 border-t pt-4 @min-[54rem]/backup-details:border-t-0 @min-[54rem]/backup-details:border-l @min-[54rem]/backup-details:pt-0 @min-[54rem]/backup-details:pl-5'
          aria-label={t('Expiration cleanup')}
        >
          <div className='flex min-h-7 items-center gap-2'>
            <HugeiconsIcon
              icon={Calendar03Icon}
              size={16}
              className='text-muted-foreground'
              aria-hidden='true'
            />
            <h3 className='text-sm font-medium'>{t('Expiration cleanup')}</h3>
          </div>
          <dl className='grid grid-cols-2 gap-x-5 gap-y-4 text-xs'>
            <div className='flex min-w-0 flex-col gap-1.5'>
              <dt className='text-muted-foreground shrink-0'>
                {t('Last cleanup')}
              </dt>
              <dd className='min-w-0 break-words tabular-nums'>
                {formatTimestampToDate(status.cleanup.last_run_at)}
              </dd>
            </div>
            <div className='flex min-w-0 flex-col gap-1.5'>
              <dt className='text-muted-foreground shrink-0'>
                {t('Next cleanup')}
              </dt>
              <dd className='min-w-0 break-words tabular-nums'>
                {formatTimestampToDate(status.cleanup.next_run_at)}
              </dd>
            </div>
            <div className='flex min-w-0 flex-col gap-1.5'>
              <dt className='text-muted-foreground'>{t('Backups deleted')}</dt>
              <dd className='tabular-nums'>
                {formatNumber(status.cleanup.deleted_count, locale)}
              </dd>
            </div>
            <div className='flex min-w-0 flex-col gap-1.5'>
              <dt className='text-muted-foreground'>{t('Space released')}</dt>
              <dd className='shrink-0 tabular-nums'>
                {formatBytes(status.cleanup.freed_bytes, locale)}
              </dd>
            </div>
          </dl>
        </section>
        <section
          aria-label={t('Backup client tool')}
          className='border-border/60 flex min-w-0 flex-col gap-3 border-t pt-4 @min-[54rem]/backup-details:border-t-0 @min-[54rem]/backup-details:border-l @min-[54rem]/backup-details:pt-0 @min-[54rem]/backup-details:pl-5'
        >
          <div className='flex min-h-7 items-center gap-2'>
            <HugeiconsIcon
              icon={Database01Icon}
              size={16}
              className='text-muted-foreground'
              aria-hidden='true'
            />
            <h3 className='text-sm font-medium'>{t('Backup client tool')}</h3>
          </div>
          <div className='flex min-w-0 flex-wrap items-center gap-x-6 gap-y-3 text-xs @min-[54rem]/backup-details:flex-col @min-[54rem]/backup-details:items-start'>
            <div className='flex min-w-0 flex-col gap-1'>
              <span className='break-words'>
                {status.database.tool_version || t('Unavailable')}
              </span>
              {status.database.tool_path &&
                status.database.tool_path !== 'application driver' && (
                  <span className='text-muted-foreground break-all'>
                    {status.database.tool_path}
                  </span>
                )}
            </div>
            <dl>
              <div className='flex min-w-0 flex-wrap items-baseline gap-x-2 gap-y-1'>
                <dt className='text-muted-foreground'>{t('Executor')}</dt>
                <dd className='break-all'>
                  {status.executor || t('Not configured')}
                </dd>
              </div>
            </dl>
            <p className='text-muted-foreground'>
              {t('Manifest storage: {{size}}', {
                size: formatBytes(status.metadata_bytes, locale),
              })}
            </p>
          </div>
          {status.database.separate_log_database && (
            <p className='text-muted-foreground min-w-0 text-xs leading-relaxed'>
              {t('The separately configured log database is excluded.')}
            </p>
          )}
        </section>
      </div>
    </div>
  )
}
