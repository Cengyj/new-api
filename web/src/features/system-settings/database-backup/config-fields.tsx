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
import { useId, type ReactNode } from 'react'
import { useFormContext, useWatch } from 'react-hook-form'
import { useTranslation } from 'react-i18next'

import { PasswordInput } from '@/components/password-input'
import { FieldLegend, FieldSet } from '@/components/ui/field'
import {
  FormControl,
  FormDescription,
  FormField,
  FormItem,
  FormLabel,
  FormMessage,
} from '@/components/ui/form'
import { Input } from '@/components/ui/input'
import { NativeSelect, NativeSelectOption } from '@/components/ui/native-select'
import { Switch } from '@/components/ui/switch'
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from '@/components/ui/tooltip'

import {
  SettingsSwitchContent,
  SettingsSwitchItem,
  SettingsFormGrid,
  SettingsFormGridItem,
} from '../components/settings-form-layout'
import { parseR2AccountInput, type BackupFormValues } from './config-schema'

export function BackupEnabledSwitch() {
  const { t } = useTranslation()
  const form = useFormContext<BackupFormValues>()
  return (
    <FormField
      control={form.control}
      name='enabled'
      render={({ field }) => (
        <SettingsSwitchItem className='gap-2 py-0'>
          <SettingsSwitchContent>
            <FormLabel className='text-muted-foreground text-xs font-normal'>
              {t('Enable R2 backups')}
            </FormLabel>
          </SettingsSwitchContent>
          <Tooltip>
            <FormControl>
              <TooltipTrigger
                render={
                  <Switch
                    checked={field.value}
                    onCheckedChange={field.onChange}
                    disabled={form.formState.isSubmitting}
                  />
                }
              />
            </FormControl>
            <TooltipContent>
              {t(
                'Controls scheduled backups, expiration cleanup and background retries. Manual operations remain available.'
              )}
            </TooltipContent>
          </Tooltip>
        </SettingsSwitchItem>
      )}
    />
  )
}

type TextFieldName = Exclude<
  keyof BackupFormValues,
  'enabled' | 'schedule_enabled' | 'jurisdiction'
>

function BackupTextField(props: {
  name: TextFieldName
  label: string
  description?: string
  status?: string
  type?: 'text' | 'password'
  numeric?: boolean
}) {
  const { t } = useTranslation()
  const form = useFormContext<BackupFormValues>()
  return (
    <FormField
      control={form.control}
      name={props.name}
      render={({ field }) => (
        <FormItem className='min-w-0 gap-2'>
          <FormLabel className='text-foreground/80 text-xs font-normal'>
            {t(props.label)}
          </FormLabel>
          <FormControl>
            {props.type === 'password' ? (
              <PasswordInput
                {...field}
                autoComplete='new-password'
                spellCheck={false}
                className='[&_input]:bg-background [&_input]:h-9 [&_input]:pe-9 [&_input]:shadow-none'
              />
            ) : (
              <Input
                {...field}
                type='text'
                className='bg-background h-9 shadow-none'
                inputMode={props.numeric ? 'decimal' : undefined}
                autoComplete='off'
                spellCheck={false}
              />
            )}
          </FormControl>
          {(props.description || props.status) && (
            <FormDescription className='text-xs leading-5'>
              {props.description && t(props.description)}
              {props.status && (
                <span
                  className={props.description ? 'mt-1 block' : 'block'}
                  role='status'
                >
                  {t(props.status)}
                </span>
              )}
            </FormDescription>
          )}
          <FormMessage />
        </FormItem>
      )}
    />
  )
}

function BackupSettingsCard(props: {
  title: string
  actions?: ReactNode
  disabled: boolean
  onChange?: () => void
  children: ReactNode
}) {
  const headingId = useId()
  // Share the header and field rows when the cards sit side by side.
  // The native fieldset still disables its controls during submission.
  return (
    <div className='border-border/70 bg-muted/10 min-w-0 rounded-xl border px-4 pb-4 sm:px-5 sm:pb-5 xl:row-span-5 xl:grid xl:grid-rows-subgrid sm:[&_label]:min-h-[2lh] sm:[&_label]:items-end'>
      <FieldSet
        aria-labelledby={headingId}
        disabled={props.disabled}
        onChange={props.onChange}
        className='min-w-0 gap-5 xl:contents'
      >
        <FieldLegend
          variant='label'
          className='border-border/60 text-foreground/80 float-left mb-0 flex min-h-13 w-full flex-wrap items-center justify-between gap-x-3 gap-y-2 border-b py-3 data-[variant=label]:text-sm'
        >
          <span id={headingId}>{props.title}</span>
          {props.actions}
        </FieldLegend>
        {props.children}
      </FieldSet>
    </div>
  )
}

export function R2ConnectionFields(props: {
  disabled: boolean
  onConnectionChange: () => void
  secretConfigured: boolean
  buckets: string[]
  actions?: ReactNode
  children?: ReactNode
}) {
  const { t } = useTranslation()
  const form = useFormContext<BackupFormValues>()
  const secret = useWatch({ control: form.control, name: 'secret_access_key' })
  let secretStatus = 'Not configured'
  if (props.secretConfigured) {
    secretStatus = 'Configured. Leave blank to keep the current secret.'
  }
  if (secret) {
    secretStatus = 'New secret entered; save settings to store it.'
  }

  return (
    <BackupSettingsCard
      title={t('Connection settings')}
      disabled={props.disabled}
      onChange={props.onConnectionChange}
      actions={props.actions}
    >
      <SettingsFormGrid className='items-start gap-x-4 gap-y-5 sm:grid-cols-2 sm:gap-y-3 xl:row-span-3 xl:grid-rows-subgrid'>
        <FormField
          control={form.control}
          name='account_id'
          render={({ field }) => (
            <FormItem className='min-w-0 gap-2'>
              <FormLabel className='text-foreground/80 text-xs font-normal'>
                {t('R2 Account ID')}
              </FormLabel>
              <FormControl>
                <Input
                  {...field}
                  className='bg-background h-9 shadow-none'
                  placeholder={t('Paste an Account ID or S3 endpoint')}
                  autoComplete='off'
                  spellCheck={false}
                  onBlur={() => {
                    const parsed = parseR2AccountInput(field.value)
                    if (
                      parsed &&
                      field.value.trim().toLowerCase().startsWith('https://')
                    ) {
                      form.setValue('account_id', parsed.accountID, {
                        shouldDirty: true,
                        shouldValidate: true,
                      })
                      form.setValue('jurisdiction', parsed.jurisdiction, {
                        shouldDirty: true,
                        shouldValidate: true,
                      })
                    }
                    field.onBlur()
                  }}
                />
              </FormControl>
              <FormDescription className='text-xs leading-5'>
                {t('Pasting an endpoint also fills in the jurisdiction.')}
              </FormDescription>
              <FormMessage />
            </FormItem>
          )}
        />
        <FormField
          control={form.control}
          name='jurisdiction'
          render={({ field }) => (
            <FormItem className='min-w-0 gap-2'>
              <FormLabel className='text-foreground/80 text-xs font-normal'>
                {t('Bucket jurisdiction')}
              </FormLabel>
              <FormControl>
                <NativeSelect
                  {...field}
                  className='[&_select]:bg-background w-full [&_select]:h-9'
                >
                  <NativeSelectOption value=''>
                    {t('Default jurisdiction')}
                  </NativeSelectOption>
                  <NativeSelectOption value='eu'>
                    {t('European Union')}
                  </NativeSelectOption>
                  <NativeSelectOption value='us'>
                    {t('United States (US)')}
                  </NativeSelectOption>
                  <NativeSelectOption value='fedramp'>
                    FedRAMP
                  </NativeSelectOption>
                </NativeSelect>
              </FormControl>
              <FormDescription className='text-xs leading-5'>
                {t('Choose the jurisdiction shown beside your S3 endpoint.')}
              </FormDescription>
              <FormMessage />
            </FormItem>
          )}
        />
        <BackupTextField name='access_key_id' label='R2 Access Key ID' />
        <BackupTextField
          name='secret_access_key'
          label='R2 Secret Access Key'
          type='password'
          status={secretStatus}
        />
        <SettingsFormGridItem className='flex flex-col gap-2'>
          <BackupTextField name='bucket' label='Bucket name' />
          {props.buckets.length > 0 && (
            <FormItem className='min-w-0 gap-2'>
              <FormLabel
                htmlFor='database-backup-bucket-picker'
                className='text-foreground/80 text-xs font-normal'
              >
                {t('Choose an existing bucket')}
              </FormLabel>
              <NativeSelect
                id='database-backup-bucket-picker'
                className='[&_select]:bg-background w-full [&_select]:h-9'
                value=''
                onChange={(event) =>
                  form.setValue('bucket', event.target.value, {
                    shouldDirty: true,
                    shouldValidate: true,
                  })
                }
              >
                <NativeSelectOption value=''>
                  {t('Choose an existing bucket')}
                </NativeSelectOption>
                {props.buckets.map((bucket) => (
                  <NativeSelectOption key={bucket} value={bucket}>
                    {bucket}
                  </NativeSelectOption>
                ))}
              </NativeSelect>
            </FormItem>
          )}
        </SettingsFormGridItem>
        <BackupTextField
          name='prefix'
          label='Deployment backup prefix'
          description='Use the original prefix to find existing backups.'
        />
      </SettingsFormGrid>
      {props.children && (
        <div className='border-border/60 flex min-w-0 flex-col gap-3 border-t pt-4'>
          {props.children}
        </div>
      )}
    </BackupSettingsCard>
  )
}

export function BackupPolicyFields(props: { disabled: boolean }) {
  const form = useFormContext<BackupFormValues>()
  const { t } = useTranslation()
  return (
    <BackupSettingsCard
      title={t('Backup limits and schedule')}
      disabled={props.disabled}
    >
      <SettingsFormGrid className='items-start gap-x-4 gap-y-5 sm:grid-cols-2 sm:gap-y-3 xl:row-span-4 xl:grid-rows-subgrid'>
        <FormField
          control={form.control}
          name='schedule_enabled'
          render={({ field }) => (
            <FormItem className='min-w-0 gap-2'>
              <FormLabel className='text-foreground/80 text-xs font-normal'>
                {t('Backup schedule')}
              </FormLabel>
              <FormControl>
                <NativeSelect
                  ref={field.ref}
                  name={field.name}
                  onBlur={field.onBlur}
                  value={field.value ? 'interval' : 'manual'}
                  onChange={(event) =>
                    field.onChange(event.target.value === 'interval')
                  }
                  className='[&_select]:bg-background w-full [&_select]:h-9'
                >
                  <NativeSelectOption value='manual'>
                    {t('Manual only')}
                  </NativeSelectOption>
                  <NativeSelectOption value='interval'>
                    {t('Fixed interval')}
                  </NativeSelectOption>
                </NativeSelect>
              </FormControl>
            </FormItem>
          )}
        />
        <BackupTextField
          name='interval_hours'
          label='Backup interval (hours)'
          numeric
          description='Runs in the background. Manual backups keep this schedule.'
        />
        <BackupTextField
          name='daily_limit'
          label='Maximum uploads per day'
          numeric
          description='Verified uploads only, across manual and scheduled backups.'
        />
        <BackupTextField
          name='capacity_gib'
          label='R2 capacity limit (GiB)'
          numeric
          description='1 GiB = 1,073,741,824 bytes; this prefix only.'
        />
        <BackupTextField
          name='retention_days'
          label='R2 maximum retention (days)'
          numeric
          description='Blank disables cleanup; each day is 24 hours from the snapshot.'
        />
        <SettingsFormGridItem span='full' className='sm:col-span-2'>
          <BackupTextField
            name='timezone'
            label='Quota settlement time zone'
            description='IANA zone for daily limits. Dates use your browser’s time zone.'
          />
        </SettingsFormGridItem>
      </SettingsFormGrid>
    </BackupSettingsCard>
  )
}
