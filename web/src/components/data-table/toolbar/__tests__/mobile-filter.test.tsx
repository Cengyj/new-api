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
import type { ColumnFiltersState } from '@tanstack/react-table'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import i18next from 'i18next'
import { useState, type ComponentProps } from 'react'
import { afterEach, expect, it, onTestFinished, vi } from 'vitest'

import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'

import { useDataTable } from '../../hooks/use-data-table'
import { DataTableToolbar } from '../toolbar'

const rows = [
  { name: 'Channel', model: 'model', status: 'enabled', group: 'image' },
]
type ToolbarFilters = NonNullable<
  ComponentProps<typeof DataTableToolbar>['filters']
>

const filters: ToolbarFilters = [
  {
    columnId: 'status',
    title: 'Status',
    options: [{ value: 'enabled', label: 'Enabled' }],
  },
]

function Fixture(props: {
  collapsibleOnMobile?: boolean
  filters?: ToolbarFilters
}) {
  const [columnFilters, setColumnFilters] = useState<ColumnFiltersState>([
    { id: 'status', value: ['enabled'] },
  ])
  const [globalFilter, setGlobalFilter] = useState('')
  const { table } = useDataTable({
    data: rows,
    columns: [
      { accessorKey: 'name' },
      { accessorKey: 'model' },
      { accessorKey: 'status' },
      { accessorKey: 'group' },
    ],
    manualFiltering: true,
    manualPagination: true,
    columnFilters,
    onColumnFiltersChange: setColumnFilters,
    globalFilter,
    onGlobalFilterChange: setGlobalFilter,
  })
  return (
    <>
      <output aria-label='Group filter value'>
        {JSON.stringify(table.getColumn('group')?.getFilterValue() ?? null)}
      </output>
      <DataTableToolbar
        table={table}
        collapsibleOnMobile={props.collapsibleOnMobile}
        searchPlaceholder='Search channels'
        searchDebounceMs={50}
        // Real callers rebuild filter definitions on every render.
        filters={[...(props.filters ?? filters)]}
        additionalSearch={
          <Input
            aria-label='Model'
            value={String(table.getColumn('model')?.getFilterValue() ?? '')}
            onChange={(event) =>
              table.getColumn('model')?.setFilterValue(event.target.value)
            }
          />
        }
        preActions={<Button>Refresh</Button>}
        viewToggle={<Button>Card view</Button>}
      />
    </>
  )
}

function setMobileViewport(mobile: boolean) {
  const original = window.matchMedia
  vi.spyOn(window, 'matchMedia').mockImplementation((query) => ({
    ...original(query),
    matches: mobile && query === '(max-width: 640px)',
  }))
}

afterEach(() => {
  vi.restoreAllMocks()
})

it('shows a raw group named like a translated unit key verbatim in the mobile panel while enum and fixed labels stay translated', async () => {
  i18next.addResourceBundle(
    'en',
    'translation',
    { image: '张', Enabled: '已启用', 'All Groups': '全部分组' },
    true,
    true
  )
  onTestFinished(() => {
    i18next.removeResourceBundle('en', 'translation')
    i18next.addResourceBundle('en', 'translation', {})
  })
  setMobileViewport(true)
  const user = userEvent.setup()
  render(
    <Fixture
      collapsibleOnMobile
      filters={[
        ...filters,
        {
          columnId: 'group',
          title: 'Group',
          singleSelect: true,
          translateOptionLabels: false,
          options: [
            { label: i18next.t('All Groups'), value: 'all' },
            { label: 'image', value: 'image' },
          ],
        },
      ]}
    />
  )

  expect(screen.getByRole('button', { name: /^Status/ })).toHaveTextContent(
    '已启用'
  )
  await user.click(screen.getByRole('button', { name: /^Group/ }))
  expect(screen.getByRole('option', { name: '全部分组' })).toBeVisible()
  const option = screen.getByRole('option', { name: /^image/ })
  expect(within(option).getByTitle('image')).toHaveTextContent('image')
  await user.click(option)

  expect(screen.getByLabelText('Group filter value')).toHaveTextContent(
    '["image"]'
  )
  const trigger = screen.getByRole('button', { name: /^Group/ })
  expect(trigger).toHaveTextContent('image')
  expect(screen.queryByText('张')).not.toBeInTheDocument()
})

it('selects the second of two raw groups that differ only by trailing space with ArrowDown and Enter', async () => {
  const user = userEvent.setup()
  render(
    <Fixture
      filters={[
        {
          columnId: 'group',
          title: 'Group',
          singleSelect: true,
          translateOptionLabels: false,
          options: [
            { label: 'image', value: 'image' },
            { label: 'image ', value: 'image ' },
          ],
        },
      ]}
    />
  )

  await user.click(screen.getByRole('button', { name: /^Group/ }))
  const [first, second] = screen.getAllByRole('option', { name: 'image' })
  expect(first).toHaveAttribute('aria-selected', 'true')
  expect(second).toHaveAttribute('aria-selected', 'false')
  await user.keyboard('{ArrowDown}')
  expect(first).toHaveAttribute('aria-selected', 'false')
  expect(second).toHaveAttribute('aria-selected', 'true')
  await user.keyboard('{Enter}')

  expect(screen.getByLabelText('Group filter value')).toHaveTextContent(
    '["image "]'
  )
})

function groupFilter(options: ToolbarFilters[number]['options']) {
  return [
    {
      columnId: 'group',
      title: 'Group',
      singleSelect: true,
      translateOptionLabels: false,
      options,
    },
  ]
}

it('keeps the highlighted group when options reorder while the list is open and selects it with Enter', async () => {
  const user = userEvent.setup()
  const all = { label: 'All Groups', value: 'all' }
  const alpha = { label: 'alpha', value: 'alpha' }
  const beta = { label: 'beta', value: 'beta' }
  const { rerender } = render(
    <Fixture filters={groupFilter([all, alpha, beta])} />
  )

  await user.click(screen.getByRole('button', { name: /^Group/ }))
  await user.keyboard('{ArrowDown}')
  expect(screen.getByRole('option', { name: 'alpha' })).toHaveAttribute(
    'aria-selected',
    'true'
  )
  rerender(<Fixture filters={groupFilter([all, beta, alpha])} />)
  expect(screen.getByRole('option', { name: 'alpha' })).toHaveAttribute(
    'aria-selected',
    'true'
  )
  await user.keyboard('{Enter}')

  expect(screen.getByLabelText('Group filter value')).toHaveTextContent(
    '["alpha"]'
  )
})

it('searches the new label after an open option is masked and no longer matches the old label', async () => {
  const user = userEvent.setup()
  const { rerender } = render(
    <Fixture filters={groupFilter([{ label: 'image', value: 'image' }])} />
  )

  await user.click(screen.getByRole('button', { name: /^Group/ }))
  rerender(
    <Fixture filters={groupFilter([{ label: '••••', value: 'image' }])} />
  )
  const search = screen.getByPlaceholderText('Group')
  await user.type(search, 'image')
  expect(screen.queryAllByRole('option')).toHaveLength(0)

  await user.clear(search)
  await user.type(search, '••')
  expect(screen.getByRole('option', { name: '••••' })).toBeVisible()
})

const visibleGroups = groupFilter([
  { label: 'image', value: 'image' },
  { label: 'image_free', value: 'image_free' },
])
const maskedGroups = groupFilter([
  { label: '••••', value: 'image' },
  { label: '••••', value: 'image_free' },
])

it('keeps the active option accessible when a search narrows to the highlighted group', async () => {
  const user = userEvent.setup()
  render(<Fixture filters={visibleGroups} />)
  await user.click(screen.getByRole('button', { name: /^Group/ }))
  const search = screen.getByPlaceholderText('Group')
  await user.keyboard('{ArrowDown}')
  await user.type(search, 'free')
  const selected = screen.getByRole('option', {
    name: 'image_free',
    selected: true,
  })
  expect(search).toHaveAttribute('aria-activedescendant', selected.id)
  await user.keyboard('{Enter}')
  expect(screen.getByLabelText('Group filter value')).toHaveTextContent(
    '["image_free"]'
  )
})

it('keeps keyboard focus on the highlighted group when labels change', async () => {
  const user = userEvent.setup()
  const { rerender } = render(<Fixture filters={maskedGroups} />)
  await user.click(screen.getByRole('button', { name: /^Group/ }))
  const search = screen.getByPlaceholderText('Group')
  await user.keyboard('{ArrowDown}')
  const before = screen.getByRole('option', { selected: true })
  expect(search).toHaveAttribute('aria-activedescendant', before.id)
  rerender(<Fixture filters={visibleGroups} />)
  const current = screen.getByRole('option', {
    name: 'image_free',
    selected: true,
  })
  expect(search).toHaveAttribute('aria-activedescendant', current.id)
  await user.keyboard('{Enter}')
  expect(screen.getByLabelText('Group filter value')).toHaveTextContent(
    '["image_free"]'
  )
})

it('updates an active group search when masked names become visible before the popup unmounts', async () => {
  setMobileViewport(true)
  const user = userEvent.setup()
  const { rerender } = render(
    <Fixture collapsibleOnMobile filters={maskedGroups} />
  )
  await user.click(screen.getByRole('button', { name: /^Group/ }))
  const search = screen.getByPlaceholderText('Group')
  await user.type(search, 'image')
  expect(screen.queryByRole('option')).not.toBeInTheDocument()

  rerender(<Fixture collapsibleOnMobile filters={visibleGroups} />)
  expect(search).toHaveValue('image')
  expect(screen.getByRole('option', { name: 'image' })).toBeVisible()
  expect(screen.queryByText('No results found.')).not.toBeInTheDocument()

  rerender(<Fixture collapsibleOnMobile filters={maskedGroups} />)
  expect(screen.queryByRole('option')).not.toBeInTheDocument()
  expect(screen.getByText('No results found.')).toBeVisible()
  rerender(<Fixture collapsibleOnMobile filters={visibleGroups} />)
  await user.keyboard('{ArrowDown}')
  const active = screen.getByRole('option', {
    name: 'image_free',
    selected: true,
  })
  expect(search).toHaveAttribute('aria-activedescendant', active.id)
  await user.keyboard('{Enter}')
  expect(screen.getByLabelText('Group filter value')).toHaveTextContent(
    '["image_free"]'
  )
})

it('ranks an exact group match first and resets the search on reopen without clearing the selection', async () => {
  const user = userEvent.setup()
  const filters = groupFilter([
    { label: 'image_free', value: 'image_free' },
    { label: 'image', value: 'image' },
  ])
  render(<Fixture filters={filters} />)
  const trigger = screen.getByRole('button', { name: /^Group/ })
  await user.click(trigger)
  await user.type(screen.getByPlaceholderText('Group'), 'image')
  expect(screen.getAllByRole('option')[0]).toHaveTextContent(/^image$/)
  await user.keyboard('{Enter}{Escape}')
  expect(trigger).toHaveAttribute('aria-expanded', 'false')
  expect(screen.getByLabelText('Group filter value')).toHaveTextContent(
    '["image"]'
  )
  await user.click(trigger)
  const search = screen.getByPlaceholderText('Group')
  expect(search).toHaveValue('')
  await user.type(search, 'Clear')
  await user.click(screen.getByRole('option', { name: 'Clear filters' }))
  expect(screen.getByLabelText('Group filter value')).toHaveTextContent('null')
})

it('hides the mobile filter group while keeping reset and quick actions accessible', async () => {
  setMobileViewport(true)
  const user = userEvent.setup()
  render(<Fixture collapsibleOnMobile />)

  const collapse = screen.getByRole('button', { name: 'Collapse' })
  expect(collapse).toHaveAttribute('aria-expanded', 'true')
  expect(screen.getByPlaceholderText('Search channels')).toBeVisible()
  expect(screen.getByRole('textbox', { name: 'Model' })).toBeVisible()
  expect(screen.getByRole('button', { name: /^Status/ })).toBeVisible()
  collapse.focus()
  await user.keyboard('{Enter}')

  expect(screen.getByRole('button', { name: 'Expand' })).toHaveAttribute(
    'aria-expanded',
    'false'
  )
  expect(screen.queryByRole('textbox')).not.toBeInTheDocument()
  expect(
    screen.queryByRole('button', { name: /^Status/ })
  ).not.toBeInTheDocument()
  for (const name of ['Reset', 'Refresh', 'Card view', 'View']) {
    expect(screen.getByRole('button', { name })).toBeVisible()
    expect(screen.getByRole('button', { name })).toBeEnabled()
  }
})

it('retains mobile search and filter values after expanding and resets them while collapsed', async () => {
  setMobileViewport(true)
  const user = userEvent.setup()
  render(<Fixture collapsibleOnMobile />)

  await user.type(screen.getByPlaceholderText('Search channels'), 'production')
  await user.type(screen.getByRole('textbox', { name: 'Model' }), 'gpt')
  await user.click(screen.getByRole('button', { name: 'Collapse' }))
  await user.click(screen.getByRole('button', { name: 'Expand' }))

  expect(screen.getByPlaceholderText('Search channels')).toHaveValue(
    'production'
  )
  expect(screen.getByRole('textbox', { name: 'Model' })).toHaveValue('gpt')
  expect(screen.getByRole('button', { name: /^Status/ })).toHaveTextContent(
    'Enabled'
  )
  await user.click(screen.getByRole('button', { name: 'Collapse' }))
  await user.click(screen.getByRole('button', { name: 'Reset' }))
  await user.click(screen.getByRole('button', { name: 'Expand' }))

  expect(screen.getByPlaceholderText('Search channels')).toHaveValue('')
  expect(screen.getByRole('textbox', { name: 'Model' })).toHaveValue('')
  expect(screen.getByRole('button', { name: 'Status' })).toBeVisible()
  expect(
    screen.queryByRole('button', { name: 'Reset' })
  ).not.toBeInTheDocument()
})

it.each([
  { mobile: false, collapsibleOnMobile: true, condition: 'on desktop' },
  { mobile: true, collapsibleOnMobile: undefined, condition: 'without opt-in' },
])('keeps filters visible without a panel toggle $condition', (testCase) => {
  setMobileViewport(testCase.mobile)
  render(<Fixture collapsibleOnMobile={testCase.collapsibleOnMobile} />)

  expect(screen.getByPlaceholderText('Search channels')).toBeVisible()
  expect(screen.getByRole('textbox', { name: 'Model' })).toBeVisible()
  expect(screen.getByRole('button', { name: /^Status/ })).toBeVisible()
  expect(
    screen.queryByRole('button', { name: /^(Collapse|Expand)$/ })
  ).not.toBeInTheDocument()
})
