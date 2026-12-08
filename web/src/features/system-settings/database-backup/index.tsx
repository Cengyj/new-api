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
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'

import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { handleServerError } from '@/lib/handle-server-error'
import { ROLE } from '@/lib/roles'
import { getServerErrorMessage } from '@/lib/server-error-message'
import { useAuthStore } from '@/stores/auth-store'

import { SettingsPageFrame } from '../components/settings-page-frame'
import {
  getBackupStatus,
  getBackupTask,
  startBackupAction,
  startRestorePreflight,
} from './api'
import { BackupWorkspace } from './backup-workspace'
import { RestoreBackupDialog } from './restore-dialog'
import { backupAccessDenied, isBackupTaskActive } from './task-state'
import type { BackupStatus, PreflightResult } from './types'

const FULL_STATUS_INTERVAL_MS = 30_000

function DatabaseBackupContent(props: { accountScope: string }) {
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  const statusKey = ['database-backup', 'status', props.accountScope]
  const lastFullStatus = useRef(-Infinity)
  const [restore, setRestore] = useState<PreflightResult | null>(null)
  const statusQuery = useQuery({
    queryKey: statusKey,
    queryFn: async ({ queryKey, signal }) => {
      const cached = queryClient.getQueryState<BackupStatus>(queryKey)
      // Reconcile external configuration, queued tasks and inventory even
      // while one long-running operation continues to report progress.
      if (
        cached?.data &&
        cached.status === 'success' &&
        !cached.isInvalidated &&
        performance.now() - lastFullStatus.current < FULL_STATUS_INTERVAL_MS
      ) {
        const status = cached.data
        const active = status.tasks.filter(isBackupTaskActive)
        if (active.length === 1) {
          const task = await getBackupTask(active[0].task_id, signal)
          if (task && isBackupTaskActive(task)) {
            return {
              ...status,
              tasks: status.tasks.map((row) =>
                row.task_id === task.task_id ? task : row
              ),
            }
          }
        }
      }
      const status = await getBackupStatus(signal)
      lastFullStatus.current = performance.now()
      return status
    },
    gcTime: 0,
    retry: false,
    refetchInterval: (query) =>
      !backupAccessDenied(query.state.error) &&
      query.state.data?.tasks.some(isBackupTaskActive)
        ? 2000
        : false,
    meta: { errorToast: false },
  })
  const refreshStatus = async () => {
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: statusKey }),
      queryClient.invalidateQueries({
        queryKey: ['system-info', 'system-tasks'],
      }),
    ])
  }
  const action = useMutation({
    mutationFn: startBackupAction,
    onSettled: refreshStatus,
    onError: (error) => handleServerError(error),
  })
  const preflight = useMutation({
    mutationFn: startRestorePreflight,
    onSuccess: (result) => setRestore(result),
    onSettled: refreshStatus,
    onError: (error) => handleServerError(error),
  })

  if (statusQuery.isLoading) {
    return <LoadingState message={t('Loading database backup settings...')} />
  }
  if (!statusQuery.data || backupAccessDenied(statusQuery.error)) {
    return (
      <ErrorState
        title={t('Database backup settings could not be loaded')}
        description={getServerErrorMessage(statusQuery.error)}
        onRetry={() => void statusQuery.refetch()}
      />
    )
  }
  const status = statusQuery.data
  const busy =
    action.isPending ||
    preflight.isPending ||
    status.tasks.some(isBackupTaskActive)
  return (
    <div className='flex min-w-0 grow flex-col gap-6 pb-4'>
      {statusQuery.isError && (
        <Alert variant='destructive'>
          <AlertDescription>
            {getServerErrorMessage(statusQuery.error)}
          </AlertDescription>
        </Alert>
      )}
      <BackupWorkspace
        status={status}
        busy={busy}
        refreshing={statusQuery.isFetching}
        onRefresh={refreshStatus}
        onAction={action.mutate}
        onPreflight={preflight.mutate}
        onReviewPreflight={(task) => setRestore({ task })}
      />
      {restore && (
        <RestoreBackupDialog
          initial={restore}
          onRefresh={refreshStatus}
          onClose={() => {
            setRestore(null)
            void refreshStatus()
          }}
        />
      )}
    </div>
  )
}

export function DatabaseBackupPage() {
  const { t } = useTranslation()
  const accountScope = useAuthStore(({ auth }) =>
    auth.user?.role === ROLE.SUPER_ADMIN
      ? `${auth.user.id}/${auth.session?.sid ?? ''}`
      : null
  )
  return (
    <SettingsPageFrame title={t('Database backup')}>
      {accountScope ? (
        <DatabaseBackupContent key={accountScope} accountScope={accountScope} />
      ) : (
        <ErrorState title={t('Access Forbidden')} />
      )}
    </SettingsPageFrame>
  )
}
