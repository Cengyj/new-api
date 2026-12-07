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
import { Delete02Icon } from '@hugeicons/core-free-icons'
import { HugeiconsIcon } from '@hugeicons/react'
import { useMutation } from '@tanstack/react-query'
import { useRef, useState, type RefObject } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { ConfirmDialog } from '@/components/confirm-dialog'
import { Button } from '@/components/ui/button'
import { toIntlLocale } from '@/i18n/languages'
import { formatNumber } from '@/lib/format'
import { handleServerError } from '@/lib/handle-server-error'

import { clearBackupLogs } from './api'

export function BackupLogCleanup(props: {
  taskIDs: string[]
  logsTabRef: RefObject<HTMLElement | null>
  onRefresh: () => Promise<void>
}) {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const trigger = useRef<HTMLButtonElement>(null)
  const submitting = useRef(false)
  const [selection, setSelection] = useState<string[] | null>(null)
  const clear = useMutation({
    mutationFn: clearBackupLogs,
    onSuccess: ({ deleted_count }) => {
      toast.success(
        t('Backup log entries cleared ({{total}})', {
          total: formatNumber(deleted_count, locale),
        })
      )
      setSelection(null)
    },
    onError: (error) => handleServerError(error),
    onSettled: async () => {
      try {
        await props.onRefresh()
      } finally {
        submitting.current = false
      }
    },
  })

  return (
    <>
      <Button
        ref={trigger}
        type='button'
        variant='ghost'
        size='sm'
        className='text-muted-foreground text-xs font-normal max-sm:size-8 max-sm:p-0'
        aria-label={t('Clear backup logs')}
        title={t('Clear backup logs')}
        disabled={!props.taskIDs.length || clear.isPending}
        onClick={() => setSelection([...props.taskIDs])}
      >
        <HugeiconsIcon icon={Delete02Icon} size={14} aria-hidden='true' />
        <span className='hidden sm:inline'>{t('Clear backup logs')}</span>
      </Button>
      <ConfirmDialog
        open={selection !== null}
        onOpenChange={(open) => {
          if (!open && !submitting.current) setSelection(null)
        }}
        title={t('Clear backup logs')}
        desc={t(
          'Clear completed backup log entries ({{total}})? Backup files, entries still needed for restore, and system task history will be kept.',
          { total: formatNumber(selection?.length ?? 0, locale) }
        )}
        confirmText={t('Delete logs')}
        destructive
        isLoading={clear.isPending}
        finalFocus={() =>
          trigger.current?.disabled ? props.logsTabRef.current : trigger.current
        }
        handleConfirm={() => {
          if (!selection || submitting.current) return
          submitting.current = true
          clear.mutate(selection)
        }}
      />
    </>
  )
}
