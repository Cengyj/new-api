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
import {
  getCoreRowModel,
  getPaginationRowModel,
  useReactTable,
} from '@tanstack/react-table'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it } from 'vitest'

import { DataTablePagination } from '../pagination'

const rows = [{ id: 1 }, { id: 2 }, { id: 3 }]
const emptyRows: { id: number }[] = []

function Fixture(props: {
  empty?: boolean
  compact?: boolean
  disabled?: boolean
  pageCount?: number
  layout?: 'default' | 'spread'
}) {
  const table = useReactTable({
    data: props.empty ? emptyRows : rows,
    columns: [{ accessorKey: 'id' }],
    getCoreRowModel: getCoreRowModel(),
    getPaginationRowModel: getPaginationRowModel(),
    pageCount: props.pageCount,
    manualPagination: props.pageCount !== undefined,
    initialState: { pagination: { pageIndex: 0, pageSize: 2 } },
  })
  return (
    <DataTablePagination
      table={table}
      compact={props.compact}
      disabled={props.disabled}
      layout={props.layout}
    />
  )
}
it('moves between pages in compact mode and disables the boundary actions', async () => {
  const user = userEvent.setup()
  render(<Fixture compact />)
  expect(screen.getByText('1 / 2')).toBeVisible()
  expect(
    screen.getByRole('button', { name: 'Go to previous page' })
  ).toBeDisabled()
  await user.click(screen.getByRole('button', { name: 'Go to next page' }))
  expect(screen.getByText('2 / 2')).toBeVisible()
  expect(screen.getByRole('button', { name: 'Go to next page' })).toBeDisabled()
  await user.click(screen.getByRole('button', { name: 'Go to previous page' }))
  expect(screen.getByText('1 / 2')).toBeVisible()
})
it.each([{ compact: true }, { layout: 'spread' }] as const)(
  'shows a valid empty page with navigation disabled for %j',
  (mode) => {
    render(<Fixture empty {...mode} />)
    expect(screen.getByText('1 / 1')).toBeVisible()
    expect(screen.getByText('1 / 1')).not.toHaveClass('@lg/pagination:hidden')
    expect(
      screen.getByRole('button', { name: 'Go to previous page' })
    ).toBeDisabled()
    expect(
      screen.getByRole('button', { name: 'Go to next page' })
    ).toBeDisabled()
  }
)
it('keeps page size selection available in the default layout', () => {
  render(<Fixture />)
  expect(screen.getByRole('combobox', { name: 'Rows per page' })).toBeVisible()
  expect(screen.getByRole('navigation', { name: 'Page' })).toHaveClass(
    'justify-end',
    'overflow-clip'
  )
  expect(screen.getByRole('navigation', { name: 'Page' })).toHaveStyle({
    overflowClipMargin: 1,
  })
  expect(screen.queryByText('1 / 2')).not.toBeInTheDocument()
})

it.each(['default', 'spread'] as const)(
  'navigates directly with numbered buttons and keeps page size selection in %s layout',
  async (layout) => {
    const user = userEvent.setup()
    render(<Fixture pageCount={10} layout={layout} />)
    await user.click(screen.getByRole('button', { name: /Go to page 2/ }))
    expect(
      screen.getByRole('button', { name: /Go to page 2/ })
    ).toHaveAttribute('aria-current', 'page')
    expect(
      screen.queryByRole('textbox', { name: 'Page' })
    ).not.toBeInTheDocument()
    expect(screen.getByRole('combobox')).toBeEnabled()
    await user.click(screen.getByRole('button', { name: 'Go to last page' }))
    expect(
      screen.getByRole('button', { name: /Go to page 10/ })
    ).toHaveAttribute('aria-current', 'page')
    expect(
      screen.getByRole('button', { name: 'Go to next page' })
    ).toBeDisabled()
  }
)

it.each([{ compact: true }, {}, { layout: 'spread' }] as const)(
  'disables all pagination controls while loading for %j',
  (mode) => {
    render(<Fixture {...mode} disabled pageCount={10} />)
    for (const button of screen.getAllByRole('button')) {
      expect(button).toBeDisabled()
    }
    const select = screen.queryByRole('combobox')
    if (select) expect(select).toBeDisabled()
  }
)

it.each(['default', 'spread'] as const)(
  'keeps next-page navigation but disables last-page navigation with unknown totals in %s layout',
  async (layout) => {
    const user = userEvent.setup()
    render(<Fixture pageCount={-1} layout={layout} />)
    expect(
      screen.getByRole('button', { name: 'Go to last page' })
    ).toBeDisabled()
    await user.click(screen.getByRole('button', { name: 'Go to next page' }))
    expect(
      screen.getByRole('button', { name: 'Go to previous page' })
    ).toBeEnabled()
    if (layout === 'spread') {
      expect(screen.getByText('2 / —')).toBeVisible()
      expect(screen.getByText('2 / —')).not.toHaveClass('@lg/pagination:hidden')
    }
  }
)

it('spreads totals and page size to the left and navigation to the right without clipping controls', () => {
  render(<Fixture layout='spread' />)
  const navigation = screen.getByRole('navigation', { name: 'Page' })
  expect(navigation).toHaveClass('@container/pagination', 'w-full')
  expect(navigation).not.toHaveClass('overflow-clip', 'overflow-hidden')
  expect(navigation.style.overflowClipMargin).toBe('')

  const summary = screen.getByText('3').parentElement?.parentElement
  expect(summary).toHaveClass('flex', 'flex-wrap', 'min-w-0')
  expect(summary).toContainElement(
    screen.getByRole('combobox', { name: 'Rows per page' })
  )
  const controls = screen.getByRole('button', {
    name: 'Go to previous page',
  }).parentElement
  expect(summary).not.toContainElement(controls)
  expect(summary?.parentElement).toBe(controls?.parentElement)
  expect(controls).toHaveClass('ml-auto')
  expect(controls?.parentElement).toHaveClass(
    'w-full',
    'flex-wrap',
    'justify-between'
  )
})

it('uses container width to switch spread navigation to a current-page summary while keeping page size available', async () => {
  const user = userEvent.setup()
  render(<Fixture layout='spread' pageCount={10} />)
  expect(screen.getByText('1 / 10')).toHaveClass('@lg/pagination:hidden')
  for (const label of ['Go to first page', 'Go to last page']) {
    expect(screen.getByRole('button', { name: label })).toHaveClass(
      '@max-lg/pagination:hidden'
    )
  }
  expect(
    screen.getByRole('button', { name: /Go to page 2/ }).parentElement
  ).toHaveClass('@max-lg/pagination:hidden')
  for (const label of ['Go to previous page', 'Go to next page']) {
    expect(screen.getByRole('button', { name: label })).not.toHaveClass(
      '@max-lg/pagination:hidden'
    )
  }
  await user.click(screen.getByRole('button', { name: 'Go to next page' }))
  expect(screen.getByText('2 / 10')).toHaveAttribute('aria-live', 'polite')
  const select = screen.getByRole('combobox', { name: 'Rows per page' })
  await user.click(select)
  expect(
    screen.getAllByRole('option').map((option) => option.textContent)
  ).toEqual(['10', '20', '30', '40', '50', '100'])
  await user.click(screen.getByRole('option', { name: '20' }))
  expect(select).toHaveTextContent('20')
  expect(screen.getByText('1 / 10')).toBeVisible()
})
