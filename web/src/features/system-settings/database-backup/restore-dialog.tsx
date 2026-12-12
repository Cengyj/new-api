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
import { useMutation, useQuery } from '@tanstack/react-query'
import { Link, useNavigate } from '@tanstack/react-router'
import { useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'

import { ConfirmDialog } from '@/components/confirm-dialog'
import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import {
  SecureVerificationDialog,
  useSecureVerification,
} from '@/features/auth/secure-verification'
import { formatTimestampToDate } from '@/lib/format'
import { handleServerError } from '@/lib/handle-server-error'
import { AuthOperationError } from '@/lib/secure-verification'
import {
  getServerErrorMessage,
  getServerErrorStatus,
} from '@/lib/server-error-message'
import { useAuthStore } from '@/stores/auth-store'

import { executeRestore, getRestorePreflight } from './api'
import { BackupTaskProgress } from './task-progress'
import { backupAccessDenied, isBackupTaskActive } from './task-state'
import type { PreflightResult, RestorePreflight } from './types'

function resolveRestorePreflight(
  result?: PreflightResult
): RestorePreflight | undefined {
  if (!result) return undefined
  return 'preflight_id' in result ? result : result.preflight
}

export function RestoreBackupDialog(props: {
  initial: PreflightResult
  onClose: () => void
  onRefresh?: () => Promise<void>
}) {
  const { t } = useTranslation()
  const navigate = useNavigate()
  const verification = useSecureVerification()
  const cancelVerification = verification.cancel
  const userID = useAuthStore((state) => state.auth.user?.id)
  const sessionID = useAuthStore((state) => state.auth.session?.sid)
  const activeRequest = useRef<AbortController | null>(null)
  const executeAttempt = useRef<string | null>(null)
  const [unconfirmedPreflightID, setUnconfirmedPreflightID] = useState<
    string | null
  >(null)
  const [expiredPreflightID, setExpiredPreflightID] = useState<string | null>(
    null
  )
  const initialPreflight = resolveRestorePreflight(props.initial)
  const id =
    initialPreflight?.preflight_id ??
    ('task' in props.initial
      ? (props.initial.task.preflight_id ?? props.initial.task.task_id)
      : '')
  const unconfirmed = unconfirmedPreflightID === id
  const query = useQuery({
    queryKey: [
      'database-backup',
      'preflight',
      userID,
      sessionID,
      id,
      unconfirmed,
    ],
    queryFn: ({ signal }) => getRestorePreflight(id, signal, unconfirmed),
    initialData: unconfirmed ? undefined : props.initial,
    // A completed log row is not the preflight itself. Always reconcile it
    // when opened, including under the application's shared freshness window.
    staleTime: 0,
    gcTime: 0,
    retry: false,
    refetchInterval: (state) => {
      // The executor rejects an unusable or expired preflight with HTTP 400.
      if (
        backupAccessDenied(state.state.error) ||
        getServerErrorStatus(state.state.error) === 400
      ) {
        return false
      }
      // A submitted restore may temporarily close the management API. Reads
      // can resume when the database reopens; the write is never replayed.
      const result = state.state.data
      const ready = resolveRestorePreflight(result)
      if (unconfirmed && (state.state.error || ready)) {
        // An earlier GET can still see the preflight before execute commits.
        if (ready && ready.expires_at <= Date.now() / 1000) return false
        return Math.min(
          15_000,
          2000 *
            Math.max(
              1,
              state.state.dataUpdateCount,
              state.state.errorUpdateCount
            )
        )
      }
      if (ready) return false
      return result && 'task' in result && isBackupTaskActive(result.task)
        ? 1500
        : false
    },
    meta: { errorToast: false },
  })
  const result = query.isError ? undefined : query.data
  const task = result && 'task' in result ? result.task : undefined
  const acceptedTask =
    query.data &&
    'task' in query.data &&
    query.data.task.type === 'database_restore'
  const readOnly = unconfirmed || acceptedTask
  const preflight = readOnly ? undefined : resolveRestorePreflight(result)
  const preflightExpired =
    preflight &&
    (expiredPreflightID === preflight.preflight_id ||
      preflight.expires_at <= Date.now() / 1000)
  const restore = useMutation({
    retry: false,
    mutationFn: async (ready: RestorePreflight) => {
      if (ready.expires_at <= Date.now() / 1000) {
        throw new Error(t('Restore preflight expired. Run the checks again.'))
      }
      const controller = new AbortController()
      activeRequest.current = controller
      const proof = await verification.requestVerification({
        scope: 'database.restore',
        context: {
          backup_id: ready.backup_id,
          target_fingerprint: ready.target_fingerprint,
          preflight_id: ready.preflight_id,
        },
      })
      if (!proof || controller.signal.aborted) {
        throw new AuthOperationError('Verification cancelled', 'AUTH_CANCELLED')
      }
      if (ready.expires_at <= Date.now() / 1000) {
        throw new Error(t('Restore preflight expired. Run the checks again.'))
      }
      executeAttempt.current = ready.preflight_id
      return executeRestore(
        ready.preflight_id,
        proof.proof_token,
        controller.signal
      )
    },
    onSuccess: (result) => {
      void navigate({
        to: '/database-backup/restore/$id',
        params: { id: result.task_id },
        ignoreBlocker: true,
      })
    },
    onError: (error) => {
      if (executeAttempt.current === id) {
        // Acceptance and the progress-cookie response can be separated by a
        // lost connection. Retire this confirmation and reconcile its exact
        // preflight through the existing session-only read endpoint.
        setUnconfirmedPreflightID(id)
        void props.onRefresh?.()
        return
      }
      if (
        error instanceof AuthOperationError &&
        error.code === 'AUTH_CANCELLED'
      ) {
        return
      }
      handleServerError(error)
    },
  })

  useEffect(
    () => () => {
      activeRequest.current?.abort()
      cancelVerification()
    },
    [id, userID, sessionID, cancelVerification]
  )

  useEffect(() => {
    if (!preflight) return
    const timer = window.setTimeout(
      () => {
        setExpiredPreflightID(preflight.preflight_id)
        cancelVerification()
      },
      Math.max(0, preflight.expires_at * 1000 - Date.now())
    )
    return () => window.clearTimeout(timer)
  }, [preflight, cancelVerification])

  return (
    <>
      <ConfirmDialog
        open={!verification.isActive}
        onOpenChange={(open) => {
          if (!open && !restore.isPending) props.onClose()
        }}
        title={
          readOnly ? t('Database restore progress') : t('Restore main database')
        }
        desc={
          readOnly
            ? t(
                'This view checks the submitted restore without sending it again.'
              )
            : t(
                'Restoring overwrites main-database changes made after this snapshot.'
              )
        }
        destructive={!readOnly}
        cancelBtnText={readOnly ? t('Close') : undefined}
        confirmText={t('Verify identity and restore')}
        confirmAction={
          readOnly ? (
            <Button
              variant='outline'
              disabled={query.isFetching}
              onClick={() => void query.refetch()}
            >
              {t('Refresh status')}
            </Button>
          ) : undefined
        }
        disabled={!preflight || preflightExpired}
        isLoading={restore.isPending}
        handleConfirm={() => {
          if (preflight) restore.mutate(preflight)
        }}
        className='sm:max-w-2xl'
      >
        <div className='flex min-w-0 flex-col gap-4'>
          {preflight && (
            <dl className='grid gap-3 text-sm sm:grid-cols-2'>
              <div>
                <dt className='text-muted-foreground'>{t('Snapshot time')}</dt>
                <dd>{formatTimestampToDate(preflight.manifest.snapshot_at)}</dd>
              </div>
              <div>
                <dt className='text-muted-foreground'>
                  {t('Target database')}
                </dt>
                <dd className='break-all'>{preflight.target_name}</dd>
              </div>
              <div>
                <dt className='text-muted-foreground'>
                  {t('Database engine')}
                </dt>
                <dd>
                  {preflight.manifest.engine}{' '}
                  {preflight.manifest.database_version}
                </dd>
              </div>
              <div>
                <dt className='text-muted-foreground'>
                  {t('Preflight valid until')}
                </dt>
                <dd>{formatTimestampToDate(preflight.expires_at)}</dd>
              </div>
            </dl>
          )}
          {!readOnly && (
            <p className='text-muted-foreground text-sm'>
              {t(
                'The main database and colocated logs will be replaced. A separate log database is excluded. Writes pause only during the confirmed restore.'
              )}
            </p>
          )}
          {task && <BackupTaskProgress tasks={[task]} />}
          {!readOnly && !preflight && isBackupTaskActive(task) && (
            <LoadingState
              className='min-h-20'
              message={t(
                'Checking the backup while the database stays online...'
              )}
            />
          )}
          {query.isError && (
            <ErrorState
              className='min-h-32'
              title={
                readOnly
                  ? t(
                      'Restore status is temporarily unavailable or this access has expired.'
                    )
                  : t('Restore preflight could not be loaded')
              }
              description={getServerErrorMessage(query.error)}
              onRetry={readOnly ? undefined : () => void query.refetch()}
            />
          )}
          {readOnly && !task && (
            <Alert>
              <AlertDescription>
                {t(
                  'The restore request has no confirmed result yet. Refresh status or check the backup logs before starting another restore.'
                )}
              </AlertDescription>
            </Alert>
          )}
          {readOnly && backupAccessDenied(query.error) && (
            <Button variant='ghost' render={<Link to='/sign-in' />}>
              {t('Sign In')}
            </Button>
          )}
          {preflightExpired && (
            <p role='alert' className='text-destructive text-sm'>
              {t('Restore preflight expired. Run the checks again.')}
            </p>
          )}
          {preflight && !preflightExpired && (
            <p className='text-muted-foreground text-sm'>
              {t(
                'Download, integrity and compatibility checks passed. Confirm to pause writes and restore.'
              )}
            </p>
          )}
        </div>
      </ConfirmDialog>
      <SecureVerificationDialog {...verification.dialogProps} />
    </>
  )
}
