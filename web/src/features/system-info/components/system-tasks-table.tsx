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
import type { ReactNode } from 'react'
import { useTranslation } from 'react-i18next'

import { TimestampCell } from '@/components/activity-time-cell'
import {
  StaticDataTable,
  staticDataTableClassNames,
} from '@/components/data-table'
import { StatusBadge, type StatusVariant } from '@/components/status-badge'
import { Badge } from '@/components/ui/badge'
import { Progress } from '@/components/ui/progress'
import {
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import type {
  SystemTask,
  SystemTaskStatus,
} from '@/features/system-settings/types'
import { toIntlLocale } from '@/i18n/languages'
import { formatTimestampRelative, formatTimestampToDate } from '@/lib/format'
import { getServerMessage } from '@/lib/server-error-message'
import { cn } from '@/lib/utils'

import {
  DATABASE_BACKUP_PHASE_LABEL,
  SYSTEM_TASK_TYPE_LABEL,
} from '../constants'

const STATUS_VARIANT: Record<SystemTaskStatus, 'secondary' | 'destructive'> = {
  pending: 'secondary',
  running: 'secondary',
  succeeded: 'secondary',
  failed: 'destructive',
}

const STATUS_CLASS_NAME: Record<SystemTaskStatus, string> = {
  pending:
    'bg-amber-50 text-amber-700 dark:bg-amber-500/15 dark:text-amber-300',
  running:
    'bg-sky-50 text-sky-700 dark:bg-sky-500/15 dark:text-sky-300 [&_span]:bg-sky-500',
  succeeded:
    'bg-emerald-50 text-emerald-700 dark:bg-emerald-500/15 dark:text-emerald-300',
  failed: '',
}

const STATUS_DOT_CLASS_NAME: Record<SystemTaskStatus, string> = {
  pending: 'bg-amber-500',
  running: 'bg-sky-500',
  succeeded: 'bg-emerald-500',
  failed: 'bg-destructive',
}

const PROGRESS_BAR_CLASS_NAME: Record<SystemTaskStatus, string> = {
  pending: '[&_[data-slot=progress-indicator]]:bg-amber-500',
  running: '[&_[data-slot=progress-indicator]]:bg-sky-500',
  succeeded: '[&_[data-slot=progress-indicator]]:bg-emerald-500',
  failed: '[&_[data-slot=progress-indicator]]:bg-destructive',
}

const COMPACT_STATUS_VARIANT: Record<SystemTaskStatus, StatusVariant> = {
  pending: 'warning',
  running: 'info',
  succeeded: 'success',
  failed: 'danger',
}

const COMPACT_PROGRESS_BAR_CLASS_NAME: Record<SystemTaskStatus, string> = {
  pending: '[&_[data-slot=progress-indicator]]:bg-warning',
  running: '[&_[data-slot=progress-indicator]]:bg-info',
  succeeded: '[&_[data-slot=progress-indicator]]:bg-success',
  failed: '[&_[data-slot=progress-indicator]]:bg-destructive',
}

const TYPE_DISPLAY_ID: Record<string, string> = {
  midjourney_poll: 'drawing_task_poll',
}

function getProgress(task: SystemTask): number | null {
  const progress = (task.state as { progress?: unknown } | undefined)?.progress
  if (typeof progress !== 'number' || Number.isNaN(progress)) return null
  return Math.min(100, Math.max(0, progress))
}

type SystemTasksTableProps = {
  tasks: SystemTask[]
  density?: 'default' | 'compact'
  layout?: 'default' | 'log'
  scrollAreaClassName?: string
  emptyContent?: ReactNode
  renderActions?: (task: SystemTask) => ReactNode
}

export function SystemTasksTable(props: SystemTasksTableProps) {
  const { t, i18n } = useTranslation()
  const compact = props.density === 'compact'
  const logLayout = props.layout === 'log'

  if (props.tasks.length === 0 && props.emptyContent != null) {
    return (
      <div
        className={cn(
          'flex min-w-0 items-center justify-center rounded-md border',
          props.scrollAreaClassName
        )}
      >
        {props.emptyContent}
      </div>
    )
  }

  return (
    <StaticDataTable
      className={cn(
        props.scrollAreaClassName && 'overflow-auto overscroll-contain',
        props.scrollAreaClassName
      )}
      tableClassName={cn(
        logLayout
          ? 'min-w-[1000px] table-fixed [&_th]:whitespace-normal'
          : 'min-w-[900px]',
        compact &&
          'text-xs [&_tbody>tr]:h-14 [&_td]:px-3 [&_td]:py-2 [&_td]:text-xs [&_td]:font-normal [&_th]:px-3 [&_th]:text-xs [&_th]:font-normal [&_th]:text-muted-foreground'
      )}
      tableProps={{ withContainer: !props.scrollAreaClassName }}
      containerProps={
        props.scrollAreaClassName
          ? { role: 'region', 'aria-label': t('System Tasks'), tabIndex: 0 }
          : undefined
      }
    >
      <TableHeader
        className={cn(
          props.scrollAreaClassName && 'bg-background sticky top-0 z-10'
        )}
      >
        <TableRow
          className={
            compact
              ? staticDataTableClassNames.mutedHeaderRow
              : 'bg-muted/40 hover:bg-muted/40'
          }
        >
          <TableHead
            className={cn(
              'h-9 px-4 text-xs',
              compact ? 'w-[180px]' : 'w-[260px]',
              logLayout && 'w-[16%]'
            )}
          >
            {t('Type')}
          </TableHead>
          <TableHead
            className={cn(
              'h-9 text-xs',
              compact ? 'w-[100px]' : 'w-[130px]',
              logLayout && 'w-[9%]'
            )}
          >
            {t('Status')}
          </TableHead>
          <TableHead
            className={cn(
              'h-9 text-xs',
              compact ? 'w-[160px]' : 'w-[180px]',
              logLayout && 'w-[13%]'
            )}
          >
            {t('Progress')}
          </TableHead>
          <TableHead
            className={cn(
              'h-9 text-xs',
              compact ? 'w-[160px]' : 'min-w-[260px]',
              logLayout && 'min-w-0 w-[16%]'
            )}
          >
            {t('Executor')}
          </TableHead>
          <TableHead
            className={cn(
              'h-9 text-xs',
              compact ? 'w-[140px]' : 'w-[190px]',
              logLayout && 'w-[15%]'
            )}
          >
            {t('Updated')}
          </TableHead>
          <TableHead
            className={cn(
              'h-9 pr-4 text-xs',
              compact ? 'w-[240px]' : 'w-[220px]',
              logLayout && 'w-[19%]'
            )}
          >
            {t('Detail')}
          </TableHead>
          {props.renderActions && (
            <TableHead
              className={cn(
                'sticky right-0 h-9 [background-color:var(--table-header)] text-right text-xs',
                logLayout && 'w-[12%]'
              )}
            >
              {t('Actions')}
            </TableHead>
          )}
        </TableRow>
      </TableHeader>
      <TableBody>
        {props.tasks.map((task) => {
          const progress = getProgress(task)
          const typeLabel = SYSTEM_TASK_TYPE_LABEL[task.type]
          const phase =
            typeof task.state?.phase === 'string'
              ? DATABASE_BACKUP_PHASE_LABEL[task.state.phase]
              : ''
          const summary =
            typeof task.result?.summary === 'string' ? task.result.summary : ''
          let errorText = task.error ? t(task.error) : ''
          const errorMessage = task.state?.error_message
          if (
            errorMessage &&
            typeof errorMessage === 'object' &&
            'key' in errorMessage &&
            typeof errorMessage.key === 'string'
          ) {
            errorText =
              getServerMessage({
                message_key: errorMessage.key,
                message_params:
                  'params' in errorMessage ? errorMessage.params : undefined,
              }) ?? errorText
          }
          const detail = [errorText, summary ? t(summary) : '']
            .filter(Boolean)
            .join('\n')
          return (
            <TableRow key={task.task_id} className='hover:bg-muted/30'>
              <TableCell
                className={cn(
                  'px-4 py-3 align-middle',
                  compact && 'max-w-[180px] break-words whitespace-normal',
                  logLayout && 'max-w-none [overflow-wrap:anywhere]'
                )}
              >
                <div className='space-y-0.5'>
                  {(!compact || typeLabel) && (
                    <div className='font-medium'>
                      {t(typeLabel ?? task.type)}
                    </div>
                  )}
                  {(!compact || !typeLabel) && (
                    <div className='text-muted-foreground font-mono text-[11px]'>
                      {TYPE_DISPLAY_ID[task.type] ?? task.type}
                    </div>
                  )}
                  {phase && (
                    <div className='text-muted-foreground text-xs'>
                      {t(phase)}
                    </div>
                  )}
                </div>
              </TableCell>
              <TableCell className='py-3 align-middle'>
                {compact ? (
                  <StatusBadge
                    label={t(task.status)}
                    variant={COMPACT_STATUS_VARIANT[task.status]}
                    type='text'
                    showDot
                    copyable={false}
                    className={
                      logLayout
                        ? '[&>span]:overflow-visible [&>span]:break-words [&>span]:text-clip [&>span]:whitespace-normal'
                        : undefined
                    }
                  />
                ) : (
                  <Badge
                    variant={STATUS_VARIANT[task.status]}
                    className={cn('gap-1.5', STATUS_CLASS_NAME[task.status])}
                  >
                    <span
                      className={cn(
                        'size-1.5 rounded-full',
                        STATUS_DOT_CLASS_NAME[task.status]
                      )}
                      aria-hidden='true'
                    />
                    {t(task.status)}
                  </Badge>
                )}
              </TableCell>
              <TableCell className='py-3 align-middle'>
                <div
                  className={cn(
                    'flex items-center gap-2',
                    logLayout && 'min-w-0'
                  )}
                >
                  <Progress
                    value={progress ?? 0}
                    className={cn(
                      compact ? 'w-20' : 'w-24',
                      compact
                        ? COMPACT_PROGRESS_BAR_CLASS_NAME[task.status]
                        : PROGRESS_BAR_CLASS_NAME[task.status],
                      logLayout && 'min-w-0 flex-1'
                    )}
                  />
                  <span
                    className={cn(
                      'text-muted-foreground text-right text-xs tabular-nums',
                      compact ? 'w-8' : 'w-10',
                      logLayout && 'shrink-0'
                    )}
                  >
                    {progress === null ? '-' : `${progress}%`}
                  </span>
                </div>
              </TableCell>
              <TableCell
                className={cn(
                  'text-muted-foreground py-3 align-middle text-xs',
                  compact
                    ? 'max-w-[160px] break-words whitespace-normal'
                    : 'max-w-[280px] truncate font-mono',
                  logLayout && 'max-w-none [overflow-wrap:anywhere]'
                )}
              >
                {task.locked_by || '-'}
              </TableCell>
              <TableCell
                className='text-muted-foreground py-3 align-middle text-xs whitespace-nowrap'
                title={formatTimestampToDate(task.updated_at)}
              >
                {logLayout ? (
                  <TimestampCell
                    timestamp={task.updated_at}
                    format='absolute'
                    justNowLabel={t('Just now')}
                    className='leading-4 whitespace-normal'
                  />
                ) : (
                  formatTimestampRelative(
                    task.updated_at,
                    'seconds',
                    toIntlLocale(i18n.language)
                  )
                )}
              </TableCell>
              <TableCell
                className={cn(
                  'py-3 pr-4 align-middle text-xs',
                  compact
                    ? 'max-w-[240px] break-words whitespace-normal'
                    : 'max-w-[220px]',
                  logLayout && 'max-w-none [overflow-wrap:anywhere]'
                )}
                title={detail || undefined}
              >
                {errorText && (
                  <p
                    className={cn(
                      'text-destructive',
                      compact ? 'whitespace-pre-wrap' : 'truncate'
                    )}
                  >
                    {errorText}
                  </p>
                )}
                {summary && (
                  <p
                    className={cn(
                      'text-muted-foreground',
                      compact ? 'whitespace-pre-wrap' : 'truncate'
                    )}
                  >
                    {t(summary)}
                  </p>
                )}
                {!detail && '-'}
              </TableCell>
              {props.renderActions && (
                <TableCell className='bg-background sticky right-0 py-3 text-right align-middle group-hover:[background-color:color-mix(in_oklch,var(--muted)_30%,var(--background))]'>
                  {props.renderActions(task)}
                </TableCell>
              )}
            </TableRow>
          )
        })}
      </TableBody>
    </StaticDataTable>
  )
}
