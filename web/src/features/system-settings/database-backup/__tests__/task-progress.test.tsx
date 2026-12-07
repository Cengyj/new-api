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
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'

import { SystemTasksTable } from '@/features/system-info/components/system-tasks-table'
import { formatTimestampToDate } from '@/lib/format'

import { BackupTaskProgress } from '../task-progress'
import type { BackupTask } from '../types'
import { task } from './fixtures'

function completedBackups(): BackupTask[] {
  return Array.from({ length: 25 }, (_, index) => ({
    ...task,
    task_id: `backup-task-${index + 1}`,
    status: 'succeeded',
    phase: 'completed',
    progress: 100,
    result: `Completed backup ${index + 1}`,
  }))
}

it.each([false, true])(
  'uses compact styles and the expected column layout with pagination %s',
  (paginated) => {
    const view = render(
      <BackupTaskProgress
        tasks={[task]}
        executor='backup-node'
        paginated={paginated}
        onReviewPreflight={paginated ? vi.fn() : undefined}
      />
    )

    const table = screen.getByRole('table')
    expect(table).toHaveClass(
      'text-xs',
      '[&_tbody>tr]:h-14',
      '[&_td]:text-xs',
      '[&_td]:font-normal',
      '[&_th]:text-xs',
      '[&_th]:font-normal',
      '[&_th]:text-muted-foreground'
    )
    expect(screen.getAllByRole('row')[0]).toHaveClass(
      '[background-color:var(--table-header)]'
    )
    expect(screen.getByText('Database backup')).toBeVisible()
    expect(screen.getByText('Exporting a consistent snapshot')).toBeVisible()
    expect(screen.queryByText('database_backup')).not.toBeInTheDocument()

    const status = screen
      .getByText('running')
      .closest('[data-slot="status-badge"]')
    expect(status).toHaveClass('text-info')
    expect(status).not.toHaveClass('rounded-4xl')
    expect(status?.querySelector('[aria-hidden="true"]')).toHaveClass(
      'rounded-full',
      'bg-info'
    )
    expect(screen.getByRole('progressbar')).toHaveAttribute(
      'aria-valuenow',
      '20'
    )
    expect(table.querySelector('[data-slot="progress-track"]')).toHaveClass(
      'h-1'
    )
    expect(screen.getByText('20%')).toBeVisible()
    const headers = screen.getAllByRole('columnheader')
    const cells = within(screen.getAllByRole('row')[1]).getAllByRole('cell')
    if (paginated) {
      expect(headers.map((header) => header.textContent)).toEqual([
        'Type',
        'Status',
        'Progress',
        'Executor',
        'Updated',
        'Detail',
        'Actions',
      ])
      expect(table).toHaveClass(
        'table-fixed',
        'min-w-[1000px]',
        '[&_th]:whitespace-normal'
      )
      for (const [label, width] of [
        ['Type', 'w-[16%]'],
        ['Status', 'w-[9%]'],
        ['Progress', 'w-[13%]'],
        ['Executor', 'w-[16%]'],
        ['Updated', 'w-[15%]'],
        ['Detail', 'w-[19%]'],
        ['Actions', 'w-[12%]'],
      ]) {
        expect(screen.getByRole('columnheader', { name: label })).toHaveClass(
          width
        )
      }
      expect(within(cells[0]).getByText('Database backup')).toBeVisible()
      expect(
        within(cells[0]).getByText('Exporting a consistent snapshot')
      ).toBeVisible()
      expect(
        within(cells[0]).queryByText('backup-node')
      ).not.toBeInTheDocument()
      expect(within(cells[1]).getByText('running')).toBeVisible()
      expect(
        within(cells[1]).queryByRole('progressbar')
      ).not.toBeInTheDocument()
      expect(within(cells[2]).getByRole('progressbar')).toHaveClass(
        'min-w-0',
        'flex-1'
      )
      expect(within(cells[2]).getByText('20%')).toBeVisible()
      expect(within(cells[3]).getByText('backup-node')).toBeVisible()
      const updated = within(cells[4]).getByText(
        formatTimestampToDate(task.updated_at)
      )
      expect(updated).toBeVisible()
      expect(updated).toHaveAttribute(
        'datetime',
        new Date(task.updated_at * 1000).toISOString()
      )
      expect(cells[4]).toHaveAttribute(
        'title',
        formatTimestampToDate(task.updated_at)
      )
      expect(updated).toHaveClass('whitespace-normal')
      expect(updated).not.toHaveClass('w-[10ch]')
      expect(cells[5]).toHaveTextContent('-')
      view.rerender(
        <BackupTaskProgress
          tasks={[
            {
              ...task,
              type: 'database_restore_preflight',
              status: 'succeeded',
              phase: 'awaiting_confirmation',
              progress: 100,
            },
          ]}
          paginated
          onReviewPreflight={vi.fn()}
        />
      )
      const action = screen.getByRole('button', {
        name: 'Review restore preflight',
      })
      expect(action).toBeVisible()
      expect(action).toHaveAttribute('aria-label', 'Review restore preflight')
      expect(action).toHaveAttribute('title', 'Review restore preflight')
      expect(action.querySelector('svg')).toHaveAttribute('aria-hidden', 'true')
      expect(within(action).getByText('Review restore preflight')).toHaveClass(
        'hidden',
        'sm:inline'
      )
      expect(action).toHaveClass('whitespace-normal')
      expect(action).not.toHaveClass('truncate')
    } else {
      expect(headers.map((header) => header.textContent)).toEqual([
        'Type',
        'Status',
        'Progress',
        'Executor',
        'Updated',
        'Detail',
      ])
      expect(table).not.toHaveClass('table-fixed')
      expect(
        within(cells[0]).getByText('Exporting a consistent snapshot')
      ).toBeVisible()
      expect(within(cells[2]).getByRole('progressbar')).toBeVisible()
      expect(within(cells[3]).getByText('backup-node')).toBeVisible()
      expect(
        screen.getByTitle(formatTimestampToDate(task.updated_at))
      ).toBeVisible()
    }
  }
)

it.each([false, true])(
  'wraps complete executor, error and result text with pagination %s',
  (paginated) => {
    const executor = 'backup-node-with-a-long-persistent-volume-identifier'
    const reason =
      'The configured bucket did not allow deleting the temporary connection test object.'
    const result =
      'The previous verified backup remains available in the persistent backup directory.'
    render(
      <BackupTaskProgress
        executor={executor}
        paginated={paginated}
        tasks={[
          {
            ...task,
            status: 'failed',
            phase: 'failed',
            error: 'Fallback error',
            error_message: {
              key: 'R2 test object cleanup failed: {{reason}}',
              params: { reason },
            },
            result,
          },
        ]}
      />
    )

    const cells = within(screen.getAllByRole('row')[1]).getAllByRole('cell')
    const executorCell = screen.getByText(executor).closest('td')
    if (paginated) {
      expect(
        screen.getByRole('columnheader', { name: 'Executor' })
      ).toHaveClass('w-[16%]')
      expect(executorCell).toBe(cells[3])
      expect(executorCell).not.toHaveClass('max-w-[160px]')
    } else {
      expect(
        screen.getByRole('columnheader', { name: 'Executor' })
      ).toHaveClass('w-[160px]')
    }
    expect(executorCell).toHaveClass('break-words', 'whitespace-normal')
    expect(executorCell).not.toHaveClass('font-mono')
    expect(executorCell).not.toHaveClass('truncate')
    const error = screen.getByText(`R2 test object cleanup failed: ${reason}`)
    expect(error).toBeVisible()
    expect(screen.queryByText('Fallback error')).not.toBeInTheDocument()
    expect(error).not.toHaveClass('truncate')
    expect(error.closest('td')).toHaveClass('break-words', 'whitespace-normal')
    expect(screen.getByText(result)).toBeVisible()
    expect(screen.getByText(result)).not.toHaveClass('truncate')
    if (paginated) {
      expect(error.closest('td')).toBe(cells[5])
      expect(cells[5]).not.toHaveClass('max-w-[240px]')
      expect(within(cells[0]).getByText('Failed')).toBeVisible()
      expect(within(cells[5]).queryByText('Failed')).not.toBeInTheDocument()
      expect(within(cells[5]).getByText(result)).toBeVisible()
    }
  }
)

it('keeps unknown task types readable and preserves the default system task table', () => {
  const view = render(
    <BackupTaskProgress tasks={[{ ...task, type: 'future_backup_task' }]} />
  )
  expect(screen.getByText('future_backup_task')).toBeVisible()

  view.rerender(
    <SystemTasksTable
      tasks={[
        {
          id: 1,
          task_id: task.task_id,
          type: task.type,
          status: task.status,
          created_at: task.created_at,
          updated_at: task.updated_at,
          locked_by: 'default-node',
        },
      ]}
    />
  )
  expect(screen.getByText('Database backup')).toBeVisible()
  expect(screen.getByText('database_backup')).toBeVisible()
  expect(screen.getByRole('table')).not.toHaveClass('[&_td]:font-normal')
  expect(screen.getByRole('table')).not.toHaveClass('table-fixed')
  expect(
    screen.getAllByRole('columnheader').map((header) => header.textContent)
  ).toEqual(['Type', 'Status', 'Progress', 'Executor', 'Updated', 'Detail'])
  expect(screen.getByRole('columnheader', { name: 'Executor' })).toHaveClass(
    'min-w-[260px]'
  )
  expect(screen.getByText('default-node')).toHaveClass('truncate')
  expect(screen.getByText('running')).toHaveAttribute('data-slot', 'badge')
  expect(
    screen.queryByRole('columnheader', { name: 'Actions' })
  ).not.toBeInTheDocument()
})

it('keeps the default restore progress compact and shows all supplied tasks without pagination', () => {
  const view = render(<BackupTaskProgress tasks={[task]} />)
  const progress = screen.getByLabelText('Backup task progress')
  expect(progress).not.toHaveClass('min-h-104')
  expect(
    screen.queryByRole('navigation', { name: 'Page' })
  ).not.toBeInTheDocument()
  expect(
    screen.queryByRole('region', { name: 'System Tasks' })
  ).not.toBeInTheDocument()
  expect(screen.getAllByRole('row')).toHaveLength(2)
  expect(
    screen.queryByRole('columnheader', { name: 'Actions' })
  ).not.toBeInTheDocument()

  view.rerender(<BackupTaskProgress tasks={completedBackups()} />)
  expect(screen.getAllByRole('row')).toHaveLength(26)
  expect(screen.getByText('Completed backup 25')).toBeVisible()
})

it('keeps task scrolling inside the available log area with a sticky header and a separate pagination footer', async () => {
  const user = userEvent.setup()
  render(<BackupTaskProgress tasks={completedBackups()} paginated />)

  const progress = screen.getByLabelText('Backup task progress')
  expect(progress).toHaveClass('min-h-104', 'grow', 'flex', 'flex-col')
  const scroller = screen.getByRole('region', { name: 'System Tasks' })
  expect(scroller).toHaveClass('min-h-0', 'flex-1', 'overflow-auto')
  expect(scroller).toHaveAttribute('tabindex', '0')
  expect(scroller.querySelector('[data-slot="table-container"]')).toBeNull()
  const table = within(scroller).getByRole('table')
  expect(table).toHaveClass('table-fixed', 'min-w-[1000px]')
  expect(
    within(table)
      .getAllByRole('columnheader')
      .map((header) => header.textContent)
  ).toEqual(['Type', 'Status', 'Progress', 'Executor', 'Updated', 'Detail'])
  expect(table.querySelector('thead')).toHaveClass(
    'sticky',
    'top-0',
    'bg-background'
  )
  const footer = screen.getByRole('navigation', { name: 'Page' })
  expect(scroller).not.toContainElement(footer)
  expect(footer.parentElement).toHaveClass('shrink-0')
  await user.tab()
  expect(scroller).toHaveFocus()
})

it('starts with ten tasks and navigates next, previous, last and first pages without shrinking short pages', async () => {
  const user = userEvent.setup()
  render(<BackupTaskProgress tasks={completedBackups()} paginated />)

  expect(screen.getAllByRole('row')).toHaveLength(11)
  expect(screen.getByText('Completed backup 1')).toBeVisible()
  expect(screen.getByText('Completed backup 10')).toBeVisible()
  expect(screen.queryByText('Completed backup 11')).not.toBeInTheDocument()
  expect(
    screen.getByRole('button', { name: 'Go to previous page' })
  ).toBeDisabled()

  const firstViewport = screen.getByRole('region', { name: 'System Tasks' })
  firstViewport.scrollTop = 180
  const nextPage = screen.getByRole('button', { name: 'Go to next page' })
  await user.click(nextPage)
  expect(screen.getByRole('region', { name: 'System Tasks' }).scrollTop).toBe(0)
  expect(screen.getByRole('button', { name: 'Go to next page' })).toBe(nextPage)
  expect(nextPage).toHaveFocus()
  expect(screen.getByText('Completed backup 11')).toBeVisible()
  expect(screen.getByText('Completed backup 20')).toBeVisible()
  expect(screen.queryByText('Completed backup 1')).not.toBeInTheDocument()

  await user.click(screen.getByRole('button', { name: 'Go to previous page' }))
  expect(screen.getByText('Completed backup 1')).toBeVisible()
  await user.click(screen.getByRole('button', { name: 'Go to last page' }))
  expect(screen.getAllByRole('row')).toHaveLength(6)
  expect(screen.getByText('Completed backup 21')).toBeVisible()
  expect(screen.getByText('Completed backup 25')).toBeVisible()
  expect(screen.getByRole('button', { name: 'Go to next page' })).toBeDisabled()
  expect(screen.getByLabelText('Backup task progress')).toHaveClass('min-h-104')

  await user.click(screen.getByRole('button', { name: 'Go to first page' }))
  expect(screen.getByText('Completed backup 1')).toBeVisible()
  expect(
    screen.getByRole('button', { name: 'Go to first page' })
  ).toBeDisabled()
})

it('uses the shared page-size options and applies the selected size to task rows', async () => {
  const user = userEvent.setup()
  render(<BackupTaskProgress tasks={completedBackups()} paginated />)

  const size = screen.getByRole('combobox')
  expect(size).toHaveTextContent('10')
  screen.getByRole('region', { name: 'System Tasks' }).scrollTop = 180
  await user.click(size)
  expect(
    screen.getAllByRole('option').map((option) => option.textContent)
  ).toEqual(['10', '20', '30', '40', '50', '100'])
  await user.click(screen.getByRole('option', { name: '20' }))
  expect(size).toHaveTextContent('20')
  expect(screen.getByRole('region', { name: 'System Tasks' }).scrollTop).toBe(0)
  expect(screen.getAllByRole('row')).toHaveLength(21)
  expect(screen.queryByText('Completed backup 21')).not.toBeInTheDocument()
  await user.click(size)
  await user.click(screen.getByRole('option', { name: '100' }))
  expect(screen.getAllByRole('row')).toHaveLength(26)
  expect(screen.getByText('Completed backup 25')).toBeVisible()
  expect(screen.getByRole('button', { name: 'Go to next page' })).toBeDisabled()
})

it('clamps the current page when task history shrinks and lets the empty state shrink to its content', async () => {
  const user = userEvent.setup()
  const tasks = completedBackups()
  const view = render(<BackupTaskProgress tasks={tasks} paginated />)
  await user.click(screen.getByRole('button', { name: 'Go to last page' }))

  view.rerender(<BackupTaskProgress tasks={tasks.slice(0, 12)} paginated />)
  await waitFor(() =>
    expect(screen.getByText('Completed backup 11')).toBeVisible()
  )
  expect(screen.getAllByRole('row')).toHaveLength(3)
  expect(screen.getByText('Completed backup 12')).toBeVisible()
  expect(screen.getByRole('button', { name: 'Go to next page' })).toBeDisabled()
  expect(screen.getByRole('button', { name: /Go to page 2/ })).toHaveAttribute(
    'aria-current',
    'page'
  )

  view.rerender(<BackupTaskProgress tasks={[]} paginated />)
  expect(screen.getByText('No backup tasks yet.')).toBeVisible()
  expect(screen.queryByRole('table')).not.toBeInTheDocument()
  expect(screen.getByLabelText('Backup task progress')).toHaveClass('min-h-104')
  await waitFor(() =>
    expect(
      screen.getByRole('button', { name: 'Go to previous page' })
    ).toBeDisabled()
  )
  expect(screen.getByRole('button', { name: 'Go to next page' })).toBeDisabled()
})

it('keeps the selected page and task rows when polling refreshes the same history', async () => {
  const user = userEvent.setup()
  const tasks = completedBackups()
  const view = render(
    <BackupTaskProgress tasks={tasks} executor='backup-node' paginated />
  )
  await user.click(screen.getByRole('button', { name: 'Go to next page' }))
  const retainedRow = screen.getByText('Completed backup 11').closest('tr')
  const viewport = screen.getByRole('region', { name: 'System Tasks' })
  viewport.scrollTop = 180

  view.rerender(
    <BackupTaskProgress
      paginated
      tasks={tasks.map((item) => ({
        ...item,
        updated_at: item.updated_at + 1,
        result:
          item.task_id === 'backup-task-11' ? 'Updated backup 11' : item.result,
      }))}
      executor='backup-node'
    />
  )
  expect(screen.getByText('Updated backup 11').closest('tr')).toBe(retainedRow)
  expect(screen.getByRole('region', { name: 'System Tasks' })).toBe(viewport)
  expect(viewport.scrollTop).toBe(180)
  expect(screen.getByText('Completed backup 20')).toBeVisible()
  expect(screen.queryByText('Completed backup 1')).not.toBeInTheDocument()
  expect(screen.getByRole('button', { name: /Go to page 2/ })).toHaveAttribute(
    'aria-current',
    'page'
  )
  expect(screen.getAllByRole('row')).toHaveLength(11)
})
