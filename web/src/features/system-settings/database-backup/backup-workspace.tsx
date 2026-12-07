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
import { zodResolver } from '@hookform/resolvers/zod'
import { RefreshIcon } from '@hugeicons/core-free-icons'
import { HugeiconsIcon } from '@hugeicons/react'
import { useCallback, useEffect, useRef, useState } from 'react'
import { flushSync } from 'react-dom'
import { useForm } from 'react-hook-form'
import { useTranslation } from 'react-i18next'

import { Button } from '@/components/ui/button'
import { Form } from '@/components/ui/form'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'

import { FormDirtyIndicator } from '../components/form-dirty-indicator'
import { FormNavigationGuard } from '../components/form-navigation-guard'
import type { BackupAction } from './api'
import { BackupDetails } from './backup-details'
import { BackupHistory } from './backup-history'
import { BackupLogCleanup } from './backup-log-cleanup'
import { BackupEnabledSwitch } from './config-fields'
import { BackupConfigForm } from './config-form'
import {
  backupConfigSchema,
  backupFormDefaults,
  hasR2ConnectionConfig,
  hasUploadLimits,
  type BackupFormValues,
} from './config-schema'
import { BackupStatusOverview } from './status-overview'
import { BackupTaskProgress } from './task-progress'
import { isBackupTaskActive } from './task-state'
import type { BackupStatus, BackupTask, DatabaseBackup } from './types'

export function BackupWorkspace(props: {
  status: BackupStatus
  busy: boolean
  refreshing: boolean
  onRefresh: () => Promise<void>
  onAction: (action: BackupAction) => void
  onPreflight: (backupID: string) => void
  onReviewPreflight: (task: BackupTask) => void
}) {
  const { t, i18n } = useTranslation()
  const status = props.status
  const config = status.config
  const connected = hasR2ConnectionConfig(config)
  const latest = status.tasks[0]
  const attentionTask =
    status.tasks.find(isBackupTaskActive) ??
    (latest?.status === 'failed' || latest?.phase === 'awaiting_confirmation'
      ? latest
      : undefined)
  const taskAttentionKey = attentionTask?.task_id
  const restoreDisabled =
    props.busy || !status.database.supported || !status.restore_available
  const onPreflight = props.onPreflight
  const restoreBackup = useCallback(
    (backup: DatabaseBackup) => onPreflight(backup.id),
    [onPreflight]
  )
  const form = useForm<BackupFormValues>({
    resolver: zodResolver(backupConfigSchema),
    defaultValues: backupFormDefaults(config),
  })
  const isDirty = form.formState.isDirty
  const tabsListRef = useRef<HTMLDivElement>(null)
  const logsTabRef = useRef<HTMLButtonElement>(null)
  const logPaginationRef = useRef<HTMLDivElement>(null)
  const revealLogPagination = useCallback(() => {
    logPaginationRef.current?.scrollIntoView({
      block: 'nearest',
      inline: 'nearest',
      behavior: 'instant',
    })
  }, [])
  const [activeTab, setActiveTab] = useState<'history' | 'settings' | 'tasks'>(
    () => {
      if (taskAttentionKey) return 'tasks'
      if (connected && hasUploadLimits(config)) {
        return 'history'
      }
      return 'settings'
    }
  )
  const [lastAttentionKey, setLastAttentionKey] = useState(taskAttentionKey)
  if (taskAttentionKey && taskAttentionKey !== lastAttentionKey) {
    setLastAttentionKey(taskAttentionKey)
    if (activeTab !== 'settings' || !isDirty) setActiveTab('tasks')
  }
  useEffect(() => {
    const viewport = logPaginationRef.current?.closest('main')
    if (activeTab !== 'tasks' || !viewport) return

    let width = viewport.clientWidth
    let height = viewport.clientHeight
    const observer = new ResizeObserver(() => {
      if (width === viewport.clientWidth && height === viewport.clientHeight) {
        return
      }
      width = viewport.clientWidth
      height = viewport.clientHeight
      revealLogPagination()
    })
    observer.observe(viewport)
    return () => observer.disconnect()
  }, [activeTab, revealLogPagination])

  useEffect(() => {
    const tabList = tabsListRef.current
    const selectedTab = tabList?.querySelector<HTMLElement>(
      '[role="tab"][aria-selected="true"]'
    )
    if (!tabList || !selectedTab) return

    // Base UI handles keyboard scrolling; controlled selections must also be
    // revealed without moving focus or scrolling the page vertically.
    const viewport = tabList.getBoundingClientRect()
    const selected = selectedTab.getBoundingClientRect()
    if (selected.left < viewport.left) {
      tabList.scrollLeft += selected.left - viewport.left
    } else if (selected.right > viewport.right) {
      tabList.scrollLeft += Math.min(
        selected.left - viewport.left,
        selected.right - viewport.right
      )
    }
  }, [activeTab, i18n.language, i18n.resolvedLanguage])

  return (
    <Form {...form}>
      <FormNavigationGuard when={isDirty} />
      <FormDirtyIndicator isDirty={isDirty} />
      <BackupStatusOverview
        status={status}
        busy={props.busy}
        onAction={props.onAction}
        enabledSwitch={<BackupEnabledSwitch />}
      />
      <BackupDetails
        status={status}
        busy={props.busy}
        onAction={props.onAction}
      />
      <Tabs
        value={activeTab}
        onValueChange={(value) => {
          if (value === 'tasks') {
            flushSync(() => setActiveTab('tasks'))
            revealLogPagination()
            return
          }
          setActiveTab(value as 'history' | 'settings' | 'tasks')
        }}
        className='min-w-0 grow gap-4'
      >
        <div className='border-border/60 flex min-w-0 flex-nowrap items-end justify-between gap-2 border-b'>
          <TabsList
            ref={tabsListRef}
            aria-label={t('Database backup')}
            variant='line'
            className='no-scrollbar max-w-full min-w-0 flex-1 flex-nowrap justify-start overflow-x-auto overflow-y-hidden pt-1 pb-2 group-data-horizontal/tabs:h-11'
          >
            <TabsTrigger
              value='history'
              className='after:bg-primary data-active:text-primary h-8 flex-none px-2 text-xs font-normal focus-visible:ring-inset sm:px-3 sm:text-sm'
            >
              {t('Cloud backup history')}
            </TabsTrigger>
            <TabsTrigger
              value='tasks'
              ref={logsTabRef}
              className='after:bg-primary data-active:text-primary h-8 flex-none px-2 text-xs font-normal focus-visible:ring-inset sm:px-3 sm:text-sm'
            >
              {t('Backup logs')}
            </TabsTrigger>
            <TabsTrigger
              value='settings'
              className='after:bg-primary data-active:text-primary h-8 flex-none px-2 text-xs font-normal focus-visible:ring-inset sm:px-3 sm:text-sm'
            >
              {t('Backup settings')}
            </TabsTrigger>
          </TabsList>
          {activeTab !== 'settings' && (
            <div className='ml-auto flex shrink-0 items-center gap-2 pb-2'>
              {activeTab === 'tasks' && (
                <BackupLogCleanup
                  taskIDs={status.clearable_task_ids}
                  logsTabRef={logsTabRef}
                  onRefresh={props.onRefresh}
                />
              )}
              <Button
                type='button'
                variant='ghost'
                size='sm'
                className='text-muted-foreground text-xs font-normal max-sm:size-8 max-sm:p-0'
                aria-label={
                  activeTab === 'history'
                    ? t('Refresh cloud inventory')
                    : t('Refresh status')
                }
                title={
                  activeTab === 'history'
                    ? t('Refresh cloud inventory')
                    : t('Refresh status')
                }
                disabled={
                  activeTab === 'history'
                    ? props.busy || !connected
                    : props.refreshing
                }
                onClick={() => {
                  if (activeTab === 'history') props.onAction('refresh')
                  else void props.onRefresh()
                }}
              >
                <HugeiconsIcon
                  icon={RefreshIcon}
                  size={14}
                  aria-hidden='true'
                />
                <span className='hidden sm:inline'>
                  {activeTab === 'history' ? t('Refresh') : t('Refresh status')}
                </span>
              </Button>
            </div>
          )}
        </div>
        <TabsContent value='history' keepMounted className='min-w-0'>
          <section
            className='flex min-w-0 flex-col gap-3 py-1'
            aria-label={t('Cloud backup history')}
          >
            <BackupHistory
              backups={status.backups}
              restoreDisabled={restoreDisabled || !connected}
              onRestore={restoreBackup}
            />
          </section>
        </TabsContent>
        <TabsContent value='settings' keepMounted className='min-w-0'>
          <BackupConfigForm
            config={config}
            onRefresh={props.onRefresh}
            showSettings={() => flushSync(() => setActiveTab('settings'))}
          />
        </TabsContent>
        <TabsContent value='tasks' keepMounted className='grid min-w-0'>
          <section
            className='flex min-w-0 flex-col'
            aria-label={t('Backup logs')}
          >
            <BackupTaskProgress
              tasks={status.tasks}
              executor={status.executor}
              paginated
              paginationRef={logPaginationRef}
              onReviewPreflight={props.onReviewPreflight}
              reviewPreflightDisabled={restoreDisabled}
            />
          </section>
        </TabsContent>
      </Tabs>
    </Form>
  )
}
