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
import { useQuery } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { useTranslation } from 'react-i18next'

import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { Button } from '@/components/ui/button'
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from '@/components/ui/card'
import { formatTimestampToDate } from '@/lib/format'

import { getRestoreStatus } from './api'
import { BackupTaskProgress } from './task-progress'
import { backupAccessDenied, isBackupTaskActive } from './task-state'

export function DatabaseRestoreStatus(props: { id: string }) {
  const { t } = useTranslation()
  const query = useQuery({
    queryKey: ['database-restore-status', props.id],
    queryFn: ({ signal }) => getRestoreStatus(props.id, signal),
    staleTime: 0,
    gcTime: 0,
    refetchOnMount: 'always',
    retry: false,
    refetchInterval: (state) => {
      if (backupAccessDenied(state.state.error)) return false
      return !state.state.data || isBackupTaskActive(state.state.data)
        ? 2000
        : false
    },
    meta: { errorToast: false },
  })
  // A task ID is public to the URL. A prior mount's response is not proof
  // that this browser still has a valid progress cookie.
  const task =
    query.isFetchedAfterMount && query.isSuccess ? query.data : undefined
  return (
    <main className='mx-auto flex min-h-screen w-full max-w-5xl items-center p-4 sm:p-8'>
      <Card className='w-full min-w-0'>
        <CardHeader>
          <CardTitle>{t('Database restore progress')}</CardTitle>
          <CardDescription>
            {t(
              'This page grants read-only access to this restore operation. It does not retain administrator access.'
            )}
          </CardDescription>
        </CardHeader>
        <CardContent className='flex min-w-0 flex-col gap-4'>
          {!query.isFetchedAfterMount && query.isFetching && (
            <LoadingState message={t('Loading restore progress...')} />
          )}
          {task && (
            <>
              <BackupTaskProgress tasks={[task]} />
              <p className='text-muted-foreground text-sm'>
                {t('Last updated: {{time}}', {
                  time: formatTimestampToDate(task.updated_at),
                })}
              </p>
              {!isBackupTaskActive(task) && (
                <p className='text-sm'>
                  {t(
                    'Sign in again to access the restored database and current backup settings.'
                  )}
                </p>
              )}
            </>
          )}
          {query.isError && (
            <ErrorState
              className='min-h-40'
              title={t(
                'Restore status is temporarily unavailable or this access has expired.'
              )}
              description={t(
                'Retry to check this operation, or sign in after database service resumes.'
              )}
              onRetry={() => void query.refetch()}
            />
          )}
          <div className='flex flex-wrap gap-2'>
            <Button
              variant='outline'
              disabled={query.isFetching}
              onClick={() => void query.refetch()}
            >
              {t('Refresh status')}
            </Button>
            <Button variant='ghost' render={<Link to='/sign-in' />}>
              {t('Sign In')}
            </Button>
          </div>
        </CardContent>
      </Card>
    </main>
  )
}
