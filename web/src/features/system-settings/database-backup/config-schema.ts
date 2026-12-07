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
import { z } from 'zod'

import type {
  BackupConfig,
  BackupConfigInput,
  BackupConnectionInput,
} from './types'

const BYTES_PER_GIB = 1024 ** 3

const positiveInteger = z
  .string()
  .trim()
  .regex(/^[1-9]\d*$/, 'Enter a positive whole number.')
  .refine(
    (value) => Number.isSafeInteger(Number(value)),
    'The number is too large.'
  )

export function parseR2AccountInput(value: string): {
  accountID: string
  jurisdiction: BackupConfig['jurisdiction']
} | null {
  const input = value.trim().toLowerCase()
  if (/^[a-f\d]{32}$/.test(input)) {
    return { accountID: input, jurisdiction: '' }
  }
  // Match the original input instead of URL-normalized components so explicit
  // ports, credentials, path traversal, query strings and fragments are rejected.
  const endpoint =
    /^https:\/\/([a-f\d]{32})(?:\.(eu|us|fedramp))?\.r2\.cloudflarestorage\.com\/?$/.exec(
      input
    )
  if (!endpoint) return null
  return {
    accountID: endpoint[1],
    jurisdiction: (endpoint[2] ?? '') as BackupConfig['jurisdiction'],
  }
}

const accountSchema = z
  .string()
  .trim()
  .refine(
    (value) => value === '' || parseR2AccountInput(value) !== null,
    'Enter a 32-character Account ID or an official R2 HTTPS endpoint.'
  )
const bucketSchema = z
  .string()
  .trim()
  .refine(
    (bucket) => !bucket || /^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$/.test(bucket),
    'Invalid R2 bucket name'
  )
const prefixSchema = z
  .string()
  .trim()
  .min(1, 'Enter a backup prefix.')
  .refine(
    (prefix) =>
      new TextEncoder().encode(prefix).length <= 512 &&
      !['\\', '\r', '\n', '\u0000'].some((invalid) =>
        prefix.includes(invalid)
      ) &&
      prefix
        .split('/')
        .every((part) => part !== '' && part !== '.' && part !== '..'),
    'Invalid backup prefix'
  )
const connectionFields = {
  account_id: accountSchema,
  bucket: bucketSchema,
  access_key_id: z.string().trim(),
  secret_access_key: z
    .string()
    .refine(
      (value) => value === '' || value.trim().length > 0,
      'This field is required.'
    ),
  prefix: prefixSchema,
}

export function hasR2ConnectionConfig(config: BackupConfig): boolean {
  return (
    parseR2AccountInput(config.account_id) !== null &&
    !!config.bucket.trim() &&
    bucketSchema.safeParse(config.bucket).success &&
    prefixSchema.safeParse(config.prefix).success &&
    !!config.access_key_id.trim() &&
    config.secret_configured
  )
}

export function hasUploadLimits(config: BackupConfig): boolean {
  return (
    Number.isSafeInteger(config.capacity_bytes) &&
    config.capacity_bytes > 0 &&
    Number.isSafeInteger(config.daily_limit) &&
    config.daily_limit > 0
  )
}

function intervalSeconds(hours: string): number {
  const seconds = Number(hours) * 3600
  const rounded = Math.round(seconds)
  // A whole-second interval can acquire a floating point remainder when
  // the form converts stored seconds to hours and back.
  if (Math.abs(seconds - rounded) > Number.EPSILON * Math.abs(seconds)) {
    return Number.NaN
  }
  return rounded
}

export const backupConfigSchema = z.object({
  enabled: z.boolean(),
  ...connectionFields,
  jurisdiction: z.enum(['', 'eu', 'us', 'fedramp']),
  capacity_gib: z
    .string()
    .trim()
    .regex(/^\d+(?:\.\d+)?$/, 'Enter a positive capacity in GiB.')
    .refine(
      (value) => Math.round(Number(value) * BYTES_PER_GIB) > 0,
      'Enter a positive capacity in GiB.'
    )
    .refine(
      (value) =>
        Number.isSafeInteger(Math.round(Number(value) * BYTES_PER_GIB)),
      'The number is too large.'
    ),
  daily_limit: positiveInteger,
  retention_days: z.union([
    z.literal(''),
    positiveInteger.refine(
      (value) => Number(value) <= 365000,
      'Enter at most 365000 days.'
    ),
  ]),
  schedule_enabled: z.boolean(),
  interval_hours: z
    .string()
    .trim()
    .refine((value) => {
      const seconds = intervalSeconds(value)
      return (
        /^\d+(?:\.\d+)?$/.test(value) &&
        Number.isSafeInteger(seconds) &&
        seconds >= 60 &&
        seconds <= 366 * 24 * 3600
      )
    }, 'Enter an interval between one minute and one year.'),
  timezone: z
    .string()
    .trim()
    .refine((value) => {
      if (!value || value === 'Local' || /^[+-]/.test(value)) return false
      try {
        new Intl.DateTimeFormat('en', { timeZone: value })
        return true
      } catch {
        return false
      }
    }, 'Enter a valid IANA time zone.'),
})

export type BackupFormValues = z.infer<typeof backupConfigSchema>

export function backupFormDefaults(config: BackupConfig): BackupFormValues {
  return {
    enabled: config.enabled,
    account_id: config.account_id,
    bucket: config.bucket,
    access_key_id: config.access_key_id,
    secret_access_key: '',
    jurisdiction: config.jurisdiction,
    prefix: config.prefix,
    // Preserve legacy byte limits on save without showing scientific notation.
    capacity_gib: (
      (config.capacity_bytes || 10 * BYTES_PER_GIB) / BYTES_PER_GIB
    )
      .toFixed(20)
      .replace(/\.?0+$/, ''),
    daily_limit: String(config.daily_limit || 4),
    retention_days:
      config.retention_days == null ? '' : String(config.retention_days),
    schedule_enabled: config.schedule_enabled,
    interval_hours: String((config.interval_seconds || 21600) / 3600),
    timezone:
      config.revision > 0 && config.timezone
        ? config.timezone
        : Intl.DateTimeFormat().resolvedOptions().timeZone,
  }
}

type ConnectionField = keyof typeof connectionFields

export function connectionFieldErrors(
  values: BackupFormValues,
  config: BackupConfig,
  requireBucket: boolean
) {
  const errors: { field: ConnectionField; message: string }[] = []
  const fields: ConnectionField[] = [
    'account_id',
    'bucket',
    'prefix',
    'access_key_id',
    'secret_access_key',
  ]
  for (const field of fields) {
    if (!requireBucket && (field === 'bucket' || field === 'prefix')) continue
    const result = connectionFields[field].safeParse(values[field])
    if (!result.success) {
      errors.push({ field, message: result.error.issues[0].message })
    } else if (
      result.data === '' &&
      !(field === 'secret_access_key' && config.secret_configured)
    ) {
      errors.push({ field, message: 'This field is required.' })
    }
  }
  return errors
}

export function connectionConfigInput(
  values: BackupFormValues,
  revision: number
): BackupConnectionInput {
  const account = parseR2AccountInput(values.account_id)
  return {
    revision,
    account_id: account?.accountID ?? values.account_id.trim(),
    bucket: values.bucket.trim(),
    access_key_id: values.access_key_id.trim(),
    secret_access_key: values.secret_access_key,
    jurisdiction:
      account && /^https:\/\//i.test(values.account_id.trim())
        ? account.jurisdiction
        : values.jurisdiction,
    prefix: values.prefix.trim(),
  }
}

export function backupConfigInput(
  values: BackupFormValues,
  config: BackupConfig
): BackupConfigInput {
  return {
    ...connectionConfigInput(values, config.revision),
    enabled: values.enabled,
    capacity_bytes: Math.round(Number(values.capacity_gib) * BYTES_PER_GIB),
    daily_limit: Number(values.daily_limit),
    retention_days:
      values.retention_days === '' ? null : Number(values.retention_days),
    schedule_enabled: values.schedule_enabled,
    interval_seconds: intervalSeconds(values.interval_hours),
    timezone: values.timezone.trim(),
  }
}
