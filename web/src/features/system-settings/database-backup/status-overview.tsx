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
  ArchiveIcon,
  Calendar03Icon,
  CloudIcon,
  Database01Icon,
  Upload01Icon,
} from '@hugeicons/core-free-icons'
import { HugeiconsIcon } from '@hugeicons/react'
import type { ReactNode } from 'react'
import { useTranslation } from 'react-i18next'

import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Progress } from '@/components/ui/progress'
import { toIntlLocale } from '@/i18n/languages'
import { formatBytes, formatNumber, formatTimestampToDate } from '@/lib/format'
import { getServerMessage } from '@/lib/server-error-message'

import type { BackupAction } from './api'
import { backupUploadUnavailableReason } from './task-state'
import type { BackupStatus } from './types'

export function BackupStatusOverview(props: {
  status: BackupStatus
  busy: boolean
  onAction: (action: BackupAction) => void
  enabledSwitch?: ReactNode
}) {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const status = props.status
  const restoreReason = status.restore_reason_message
    ? getServerMessage({
        message_key: status.restore_reason_message.key,
        message_params: status.restore_reason_message.params,
      })
    : t(status.restore_reason)
  const database = status.database
  const capacity = status.capacity_known
    ? formatBytes(status.used_bytes, locale)
    : t('Unknown')
  const capacityGiB = status.config.capacity_bytes / 1024 ** 3
  let capacityLimit = t('Not configured')
  if (capacityGiB > 0) {
    // The shared number formatter allows two decimals; byte-sized limits need
    // more precision so a positive budget never appears as zero GiB.
    const limit =
      capacityGiB < 0.01
        ? new Intl.NumberFormat(locale, { maximumFractionDigits: 9 }).format(
            capacityGiB
          )
        : formatNumber(capacityGiB, locale)
    capacityLimit = `${limit} GiB`
  }
  const bucketUsageError =
    getServerMessage({
      message_key: status.bucket_usage_error_message?.key,
      message_params: status.bucket_usage_error_message?.params,
    }) || t(status.bucket_usage_error)
  const capacityPercent =
    status.capacity_known && status.config.capacity_bytes > 0
      ? Math.min(100, (status.used_bytes / status.config.capacity_bytes) * 100)
      : null
  const quotaFull =
    status.config.daily_limit > 0 &&
    status.daily_used >= status.config.daily_limit
  const unavailable =
    backupUploadUnavailableReason(status, props.busy) ??
    (quotaFull ? 'Daily limit reached' : undefined)
  let backupReason = unavailable && t(unavailable)
  const reserved = status.daily_reserved ?? 0
  if (
    !unavailable &&
    reserved >= status.config.daily_limit - status.daily_used
  ) {
    backupReason = t(
      'Upload quota is reserved for unverified backups at another destination ({{pending}} pending)',
      {
        pending: formatNumber(reserved, locale),
      }
    )
  }
  const scheduleActive = status.config.enabled && status.config.schedule_enabled

  return (
    <div className='flex min-w-0 flex-col gap-4'>
      <div className='flex flex-col items-stretch justify-between gap-4 py-1 sm:flex-row sm:items-start'>
        <div className='flex min-w-0 flex-1 items-start gap-3'>
          <span
            className='bg-primary/10 text-primary flex size-9 shrink-0 items-center justify-center rounded-xl'
            aria-hidden='true'
          >
            <HugeiconsIcon icon={Database01Icon} size={18} />
          </span>
          <div className='min-w-0'>
            <div className='flex flex-wrap items-center gap-x-3 gap-y-1'>
              <h3 className='text-muted-foreground text-xs font-normal'>
                {t('Current main database')}
              </h3>
              <span className='text-sm font-medium'>
                {database.engine || '-'} {database.version}
              </span>
            </div>
            <p className='text-muted-foreground mt-1 text-xs break-all'>
              {database.name || '-'}
            </p>
          </div>
        </div>
        <div className='flex flex-wrap items-center gap-x-4 gap-y-3 sm:justify-end'>
          <Button
            type='button'
            variant='outline'
            size='sm'
            className='border-primary/20 bg-primary/5 text-primary hover:bg-primary/10 text-xs font-normal disabled:pointer-events-auto'
            disabled={!!backupReason}
            aria-description={backupReason}
            title={backupReason}
            onClick={() => props.onAction('backup')}
          >
            <HugeiconsIcon icon={Upload01Icon} size={14} aria-hidden='true' />
            {t('Back up now')}
          </Button>
          {props.enabledSwitch}
        </div>
      </div>
      {!database.supported && (
        <Alert variant='destructive'>
          <AlertTitle>{t('Database backup is unavailable')}</AlertTitle>
          <AlertDescription>
            {t(
              database.reason ||
                'The current database or backup tool is unsupported.'
            )}
            {database.engine === 'postgres' && (
              <p>
                {t(
                  'PostgreSQL backups and restores require server version 18.0 or later and a compatible client tool.'
                )}
              </p>
            )}
          </AlertDescription>
        </Alert>
      )}
      {!status.restore_available && status.restore_reason && (
        <Alert>
          <AlertTitle>{t('Restore is unavailable')}</AlertTitle>
          <AlertDescription>{restoreReason}</AlertDescription>
        </Alert>
      )}
      {status.error && (
        <Alert variant='destructive'>
          <AlertDescription>{t(status.error)}</AlertDescription>
        </Alert>
      )}
      <dl className='bg-muted/20 border-border/60 grid min-w-0 grid-cols-2 overflow-hidden rounded-xl border xl:grid-cols-4'>
        <div className='min-w-0 p-4 sm:p-5'>
          <dt className='text-muted-foreground flex items-start gap-2 text-xs leading-5'>
            <HugeiconsIcon
              icon={CloudIcon}
              size={14}
              className='mt-0.5 shrink-0'
              aria-hidden='true'
            />
            {t('R2 bucket usage')}
          </dt>
          <dd className='mt-2 text-base font-medium tabular-nums'>
            {status.bucket_usage_known
              ? formatBytes(status.bucket_used_bytes, locale)
              : t('Unknown')}
          </dd>
          {status.bucket_usage_checked_at > 0 && (
            <dd className='text-muted-foreground mt-2 text-[11px] leading-relaxed break-words'>
              {t('Last updated: {{time}}', {
                time: formatTimestampToDate(status.bucket_usage_checked_at),
              })}
            </dd>
          )}
        </div>
        <div className='border-border/60 min-w-0 border-l p-4 sm:p-5'>
          <dt className='text-muted-foreground flex items-start gap-2 text-xs leading-5'>
            <HugeiconsIcon
              icon={ArchiveIcon}
              size={14}
              className='mt-0.5 shrink-0'
              aria-hidden='true'
            />
            {t('Deployment backups / limit')}
          </dt>
          <dd className='mt-2 flex flex-wrap items-baseline gap-x-1 text-base font-medium tabular-nums'>
            {capacity}
            <span className='text-muted-foreground text-xs font-normal'>
              {' / '}
              {capacityLimit}
            </span>
          </dd>
          <Progress
            value={capacityPercent}
            aria-label={t('R2 capacity usage')}
            className='mt-3 h-1'
          />
        </div>
        <div className='border-border/60 min-w-0 border-t p-4 sm:p-5 xl:border-t-0 xl:border-l'>
          <dt className='text-muted-foreground flex items-start gap-2 text-xs leading-5'>
            <HugeiconsIcon
              icon={Upload01Icon}
              size={14}
              className='mt-0.5 shrink-0'
              aria-hidden='true'
            />
            {t('Uploaded today / limit')}
          </dt>
          <dd className='mt-2 flex flex-wrap items-center gap-2 text-base font-medium tabular-nums'>
            <span>
              {formatNumber(status.daily_used, locale)}
              <span className='text-muted-foreground text-xs font-normal'>
                {' / '}
                {status.config.daily_limit > 0
                  ? formatNumber(status.config.daily_limit, locale)
                  : t('Not configured')}
              </span>
            </span>
            {quotaFull && (
              <Badge variant='outline'>{t('Daily limit reached')}</Badge>
            )}
          </dd>
          <dd className='text-muted-foreground mt-2 text-[11px] leading-relaxed break-words'>
            {t('Quota settlement: {{timezone}}', {
              timezone: status.config.timezone || '-',
            })}
          </dd>
        </div>
        <div className='border-border/60 min-w-0 border-t border-l p-4 sm:p-5 xl:border-t-0'>
          <dt className='text-muted-foreground flex items-start gap-2 text-xs leading-5'>
            <HugeiconsIcon
              icon={Calendar03Icon}
              size={14}
              className='mt-0.5 shrink-0'
              aria-hidden='true'
            />
            {t('Next backup')}
          </dt>
          <dd className='mt-2 text-sm leading-6 break-words tabular-nums'>
            {scheduleActive
              ? formatTimestampToDate(status.next_backup_at)
              : t('Backup schedule is off')}
          </dd>
          <dd className='text-muted-foreground mt-2 text-[11px] leading-relaxed'>
            {status.config.retention_days == null
              ? t('No expiration')
              : t('Retention limit: {{days}} days', {
                  days: formatNumber(status.config.retention_days, locale),
                })}
          </dd>
        </div>
      </dl>
      {bucketUsageError && (
        <Alert variant='destructive'>
          <AlertTitle>{t('R2 bucket usage')}</AlertTitle>
          <AlertDescription>{bucketUsageError}</AlertDescription>
        </Alert>
      )}
      {status.cleanup.error && (
        <Alert variant='destructive'>
          <AlertTitle>{t('Expiration cleanup')}</AlertTitle>
          <AlertDescription>{t(status.cleanup.error)}</AlertDescription>
        </Alert>
      )}
      {status.local_error && (
        <Alert variant='destructive'>
          <AlertTitle>{t('Local backup copy')}</AlertTitle>
          <AlertDescription>{t(status.local_error)}</AlertDescription>
        </Alert>
      )}
      {status.local?.error && status.local.error !== status.local_error && (
        <Alert variant='destructive'>
          <AlertTitle>{t('Local backup copy')}</AlertTitle>
          <AlertDescription>{t(status.local.error)}</AlertDescription>
        </Alert>
      )}
    </div>
  )
}
