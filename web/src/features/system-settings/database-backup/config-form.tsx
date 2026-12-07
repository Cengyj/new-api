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
import { useMutation } from '@tanstack/react-query'
import { useEffect, useRef, useState } from 'react'
import { useFormContext } from 'react-hook-form'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { handleServerError } from '@/lib/handle-server-error'
import {
  getServerErrorMessage,
  getServerErrorSources,
} from '@/lib/server-error-message'

import { SettingsForm } from '../components/settings-form-layout'
import { SettingsPageFormActions } from '../components/settings-page-context'
import {
  listBackupBuckets,
  saveBackupConfig,
  testBackupConnection,
} from './api'
import { BackupPolicyFields, R2ConnectionFields } from './config-fields'
import {
  backupConfigInput,
  backupFormDefaults,
  connectionConfigInput,
  connectionFieldErrors,
  type BackupFormValues,
} from './config-schema'
import type { BackupConfig, BackupConnectionInput } from './types'

export function BackupConfigForm(props: {
  config: BackupConfig
  onRefresh: () => Promise<void>
  showSettings: () => void
}) {
  const { t } = useTranslation()
  const form = useFormContext<BackupFormValues>()
  const [baseConfig, setBaseConfig] = useState(props.config)
  // Subscribing to dirtyFields also lets React Hook Form retain edited fields
  // when the administrator explicitly reviews a concurrent change.
  const hasDraft = Object.keys(form.formState.dirtyFields).length > 0
  const newerRevision = props.config.revision > baseConfig.revision
  const conflict = newerRevision && hasDraft
  const saving = useRef(false)
  const refreshOnConfigConflict = (error: unknown) => {
    if (
      getServerErrorSources(error).some(
        (source) =>
          source.message_key ===
          'Backup configuration changed; refresh before saving'
      )
    ) {
      return props.onRefresh()
    }
  }
  const save = useMutation({
    mutationFn: saveBackupConfig,
    meta: { errorToast: false },
    gcTime: 0,
  })
  const test = useMutation({
    mutationFn: testBackupConnection,
    onError: refreshOnConfigConflict,
    meta: { errorToast: false },
    gcTime: 0,
  })
  const list = useMutation({
    mutationFn: listBackupBuckets,
    onError: refreshOnConfigConflict,
    meta: { errorToast: false },
    gcTime: 0,
  })
  const resetTest = test.reset
  const resetList = list.reset
  const resetForm = form.reset
  const setFocus = form.setFocus
  const isSubmitting = form.formState.isSubmitting
  const timezoneRejected = form.formState.errors.timezone?.type === 'server'

  // The fields stay disabled until React Hook Form finishes the submission.
  useEffect(() => {
    if (timezoneRejected && !isSubmitting) setFocus('timezone')
  }, [timezoneRejected, isSubmitting, setFocus])

  useEffect(() => {
    if (!newerRevision || save.isPending) return
    resetTest()
    resetList()
    if (!hasDraft) {
      resetForm(backupFormDefaults(props.config))
      setBaseConfig(props.config)
    }
  }, [
    newerRevision,
    props.config,
    save.isPending,
    hasDraft,
    resetForm,
    resetTest,
    resetList,
  ])

  const busy =
    newerRevision ||
    isSubmitting ||
    save.isPending ||
    test.isPending ||
    list.isPending

  function connectionInput(
    requireBucket: boolean
  ): BackupConnectionInput | null {
    const values = form.getValues()
    const errors = connectionFieldErrors(values, baseConfig, requireBucket)
    form.clearErrors([
      'account_id',
      'bucket',
      'prefix',
      'access_key_id',
      'secret_access_key',
    ])
    for (const error of errors) {
      form.setError(error.field, { type: 'validate', message: error.message })
    }
    if (errors.length) {
      props.showSettings()
      form.setFocus(errors[0].field)
      return null
    }
    return connectionConfigInput(values, baseConfig.revision)
  }

  const submit = form.handleSubmit(async (values) => {
    if (newerRevision || saving.current || test.isPending || list.isPending) {
      return
    }
    if (values.enabled && !connectionInput(true)) return
    saving.current = true
    try {
      const saved = await save.mutateAsync(
        backupConfigInput(values, baseConfig)
      )
      setBaseConfig(saved)
      resetForm(backupFormDefaults(saved))
      resetTest()
      resetList()
      toast.success(t('Backup settings saved'))
    } catch (error) {
      const timezoneError = 'A valid IANA quota timezone is required'
      if (
        getServerErrorSources(error).some(
          (source) => source.message_key === timezoneError
        )
      ) {
        props.showSettings()
        form.setError('timezone', { type: 'server', message: timezoneError })
      } else {
        handleServerError(error)
      }
    } finally {
      // Release the submitted credentials while the form remains mounted.
      save.reset()
      saving.current = false
      await props.onRefresh()
    }
  }, props.showSettings)

  return (
    <>
      <SettingsPageFormActions
        onSave={() => void submit()}
        isSaving={isSubmitting}
        isSaveDisabled={busy}
        saveLabel='Save backup settings'
        resetLabel='Review latest settings'
        onReset={
          conflict
            ? () => {
                props.showSettings()
                resetForm(backupFormDefaults(props.config), {
                  keepDirtyValues: true,
                })
                setBaseConfig(props.config)
              }
            : undefined
        }
      />
      {conflict && (
        <Alert>
          <AlertDescription>
            {t(
              'Backup settings changed elsewhere. Review the latest settings with your edits before saving.'
            )}
          </AlertDescription>
        </Alert>
      )}
      <SettingsForm className='gap-y-0 py-1' onSubmit={submit}>
        <div className='grid min-w-0 grid-cols-1 gap-4 xl:grid-cols-[minmax(0,3fr)_minmax(0,2fr)] xl:gap-y-3'>
          <R2ConnectionFields
            onConnectionChange={() => {
              test.reset()
              list.reset()
            }}
            disabled={isSubmitting}
            secretConfigured={baseConfig.secret_configured}
            buckets={list.data?.buckets ?? []}
            actions={
              <span className='flex flex-wrap items-center gap-2'>
                <Button
                  type='button'
                  variant='outline'
                  size='sm'
                  disabled={busy}
                  onClick={() => {
                    const input = connectionInput(true)
                    if (input) test.mutate(input)
                  }}
                >
                  {test.isPending ? t('Testing...') : t('Test connection')}
                </Button>
                <Button
                  type='button'
                  variant='outline'
                  size='sm'
                  disabled={busy}
                  onClick={() => {
                    const input = connectionInput(false)
                    if (input) list.mutate(input)
                  }}
                >
                  {list.isPending
                    ? t('Loading...')
                    : t('List existing buckets')}
                </Button>
              </span>
            }
          >
            {(test.isSuccess ||
              test.error ||
              list.error ||
              list.data?.manual_entry_required) && (
              <>
                {test.isSuccess && (
                  <p role='status' className='text-muted-foreground text-xs'>
                    {t(
                      'List, write, read and delete checks passed. The test object was removed.'
                    )}
                  </p>
                )}
                {(test.error || list.error) && (
                  <Alert variant='destructive'>
                    <AlertDescription>
                      {getServerErrorMessage(test.error ?? list.error)}
                    </AlertDescription>
                  </Alert>
                )}
                {list.data?.manual_entry_required && (
                  <p role='status' className='text-muted-foreground text-xs'>
                    {t(
                      'Bucket listing is unavailable. Enter the bucket name and test its object permissions directly.'
                    )}
                  </p>
                )}
              </>
            )}
          </R2ConnectionFields>
          <BackupPolicyFields disabled={isSubmitting} />
        </div>
      </SettingsForm>
    </>
  )
}
