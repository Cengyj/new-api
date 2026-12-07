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
import { EyeIcon } from '@hugeicons/core-free-icons'
import { HugeiconsIcon } from '@hugeicons/react'
import { useCallback, useState, type Ref } from 'react'
import { useTranslation } from 'react-i18next'

import { DataTablePagination, useDataTable } from '@/components/data-table'
import { EmptyState } from '@/components/empty-state'
import { Button } from '@/components/ui/button'
import { SystemTasksTable } from '@/features/system-info/components/system-tasks-table'
import { cn } from '@/lib/utils'

import type { BackupTask } from './types'

export function BackupTaskProgress(props: {
  tasks: BackupTask[]
  executor?: string
  paginated?: boolean
  paginationRef?: Ref<HTMLDivElement>
  onReviewPreflight?: (task: BackupTask) => void
  reviewPreflightDisabled?: boolean
}) {
  const { t } = useTranslation()
  const [pagination, setPagination] = useState({ pageIndex: 0, pageSize: 10 })
  const ensurePageInRange = useCallback((pageCount: number) => {
    setPagination((previous) =>
      previous.pageIndex >= Math.max(1, pageCount)
        ? { ...previous, pageIndex: Math.max(0, pageCount - 1) }
        : previous
    )
  }, [])
  const { table } = useDataTable({
    data: props.tasks,
    columns: [],
    getRowId: (task) => task.task_id,
    pagination,
    onPaginationChange: setPagination,
    autoResetPageIndex: false,
    withPaginationRowModel: props.paginated ?? false,
    columnVisibilityStorageKey: false,
    columnSizingStorageKey: false,
    ensurePageInRange: props.paginated ? ensurePageInRange : undefined,
  })
  const tasks = table.getRowModel().rows.map(({ original: task, index }) => ({
    id: index,
    task_id: task.task_id,
    type: task.type,
    status: task.status,
    created_at: task.created_at,
    updated_at: task.updated_at,
    locked_by: props.executor,
    state: {
      progress: task.progress,
      phase: task.phase,
      error_message: task.error_message,
    },
    result: { summary: task.result },
    error: task.error,
  }))
  return (
    <div
      aria-live='polite'
      aria-label={t('Backup task progress')}
      className={cn(
        'min-w-0',
        props.paginated && 'flex h-104 min-h-104 grow flex-col gap-3'
      )}
    >
      <SystemTasksTable
        key={
          props.paginated
            ? `${pagination.pageIndex}-${pagination.pageSize}`
            : 'compact'
        }
        tasks={tasks}
        density='compact'
        layout={props.paginated ? 'log' : 'default'}
        renderActions={
          props.onReviewPreflight
            ? (systemTask) => {
                const task = table.getRow(systemTask.task_id).original
                if (
                  task.type !== 'database_restore_preflight' ||
                  task.phase !== 'awaiting_confirmation'
                ) {
                  return null
                }
                return (
                  <Button
                    type='button'
                    variant='ghost'
                    size='sm'
                    className='h-auto min-h-7 max-w-full py-1 text-xs font-normal whitespace-normal max-sm:size-8 max-sm:p-0'
                    aria-label={t('Review restore preflight')}
                    title={t('Review restore preflight')}
                    disabled={props.reviewPreflightDisabled}
                    onClick={() => props.onReviewPreflight?.(task)}
                  >
                    <HugeiconsIcon
                      icon={EyeIcon}
                      className='size-4 sm:hidden'
                      aria-hidden='true'
                    />
                    <span className='hidden sm:inline'>
                      {t('Review restore preflight')}
                    </span>
                  </Button>
                )
              }
            : undefined
        }
        scrollAreaClassName={props.paginated ? 'min-h-0 flex-1' : undefined}
        emptyContent={
          props.paginated ? (
            <EmptyState
              title={t('No backup tasks yet.')}
              className='min-h-0 py-6'
            />
          ) : undefined
        }
      />
      {props.paginated && (
        <div ref={props.paginationRef} className='shrink-0'>
          <DataTablePagination table={table} layout='spread' />
        </div>
      )}
    </div>
  )
}
