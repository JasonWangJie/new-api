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
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  act,
  cleanup,
  render,
  screen,
  waitFor,
  within,
} from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import i18next from 'i18next'
import { toast } from 'sonner'
import { afterEach, beforeEach, expect, test, vi } from 'vitest'

import { getGroups } from '@/features/users/api'
import { useAuthStore } from '@/stores/auth-store'

import { imageRequest } from '../api'
import { ImagePoolForm } from '../settings'
import type { ImageChannelPool } from '../types'

vi.mock('../api', () => ({ imageRequest: vi.fn() }))
vi.mock('@/features/users/api', () => ({ getGroups: vi.fn() }))
vi.mock('sonner', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

const clients: QueryClient[] = []
const openAIOptions = {
  models: [{ id: 'image-alpha', label: 'Image Alpha', channel_ids: [11] }],
  channels: [{ id: 11, name: 'OpenAI primary' }],
}
const geminiOptions = {
  models: [{ id: 'image-beta', label: 'Image Beta', channel_ids: [22] }],
  channels: [{ id: 22, name: 'Gemini account' }],
}
const savedBinding = {
  id: 22,
  binding_key: 'saved-pool',
  group: 'premium',
  platform: 'gemini',
  mode: 'model',
  model: 'image-beta',
  resolution: '',
  channel_id: 22,
  priority: 7,
}

function renderPool(pools: ImageChannelPool[] = [], canManage = true) {
  useAuthStore.getState().auth.setUser({
    id: 1,
    username: 'configuration-admin',
    role: 20,
    permissions: {
      admin_permissions: { image_config: { read: true, manage: canManage } },
    },
  })
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  clients.push(client)
  const onSuccess = vi.fn().mockResolvedValue(undefined)
  const configuration = {
    image_providers: ['openai', 'gemini'],
    media_providers: ['openai', 'gemini'],
    runtime: {},
    storage_profiles: [],
    policies: [],
    pools,
    storage_providers: [],
  }
  const view = render(
    <QueryClientProvider client={client}>
      <ImagePoolForm config={configuration} onSuccess={onSuccess} />
    </QueryClientProvider>
  )
  return {
    queryClient: client,
    onSuccess,
    refreshPools: (nextPools: typeof pools) =>
      view.rerender(
        <QueryClientProvider client={client}>
          <ImagePoolForm
            config={{ ...configuration, pools: nextPools }}
            onSuccess={onSuccess}
          />
        </QueryClientProvider>
      ),
  }
}

beforeEach(() => {
  vi.mocked(getGroups).mockResolvedValue({
    success: true,
    data: ['default', 'premium'],
  })
  vi.mocked(imageRequest).mockImplementation(async (url, method, data) => {
    if (method === 'GET' && url.includes('platform=openai')) {
      return openAIOptions
    }
    if (method === 'GET' && url.includes('platform=gemini')) {
      return geminiOptions
    }
    if (method === 'PUT' && url === '/api/option/images/pool') {
      return data
    }
    throw new Error(`Unexpected image request: ${method} ${url}`)
  })
})

afterEach(() => {
  cleanup()
  for (const client of clients) client.clear()
  clients.length = 0
  useAuthStore.getState().auth.reset()
  vi.clearAllMocks()
})

test('saved pool partitions start collapsed until their header is expanded', async () => {
  const user = userEvent.setup()
  renderPool([savedBinding])

  const partition = screen.getByRole('button', {
    name: /premium.*gemini/,
  })
  expect(partition).toHaveAttribute('aria-expanded', 'false')
  expect(screen.queryByRole('button', { name: 'Edit' })).not.toBeInTheDocument()

  await user.click(partition)

  expect(partition).toHaveAttribute('aria-expanded', 'true')
  expect(screen.getByRole('button', { name: 'Edit' })).toBeVisible()
})

test('keyboard and toolbar controls expand and collapse pool partitions', async () => {
  const user = userEvent.setup()
  renderPool([
    savedBinding,
    { ...savedBinding, binding_key: 'default-pool', group: 'default' },
  ])
  const partitions = screen.getAllByRole('button', { expanded: false })
  partitions[0].focus()

  await user.keyboard('{Enter}')

  expect(partitions[0]).toHaveAttribute('aria-expanded', 'true')
  expect(partitions[1]).toHaveAttribute('aria-expanded', 'false')
  expect(screen.getAllByRole('table')).toHaveLength(1)

  await user.keyboard(' ')

  expect(partitions[0]).toHaveAttribute('aria-expanded', 'false')
  expect(screen.queryByRole('table')).not.toBeInTheDocument()

  await user.click(screen.getByRole('button', { name: 'Expand all' }))

  for (const partition of partitions) {
    expect(partition).toHaveAttribute('aria-expanded', 'true')
  }
  expect(screen.getAllByRole('table')).toHaveLength(2)

  await user.click(screen.getByRole('button', { name: 'Collapse all' }))

  for (const partition of partitions) {
    expect(partition).toHaveAttribute('aria-expanded', 'false')
  }
  expect(screen.queryByRole('table')).not.toBeInTheDocument()
})

test('refreshing pool data keeps added resolutions inside expanded partitions while new partitions stay collapsed', async () => {
  const user = userEvent.setup()
  const { refreshPools } = renderPool([savedBinding])
  await user.click(screen.getByRole('button', { name: /premium.*gemini/ }))

  refreshPools([
    savedBinding,
    {
      ...savedBinding,
      binding_key: 'another-resolution',
      mode: 'model_resolution',
      resolution: '4K',
    },
    { ...savedBinding, binding_key: 'default-pool', group: 'default' },
  ])

  expect(
    screen.getByRole('button', { name: /premium.*gemini/ })
  ).toHaveAttribute('aria-expanded', 'true')
  expect(
    screen.getByRole('button', { name: /default.*gemini/ })
  ).toHaveAttribute('aria-expanded', 'false')
  expect(screen.getAllByRole('table')).toHaveLength(1)
  const table = screen.getByRole('table', {
    name: 'premium / gemini',
  })
  expect(within(table).getAllByRole('row')).toHaveLength(3)
  expect(within(table).getByRole('cell', { name: '4K' })).toBeVisible()
})

test('an empty channel pool disables expanding all and still offers adding a binding', () => {
  renderPool()

  expect(screen.getByRole('button', { name: 'Expand all' })).toBeDisabled()
  expect(
    screen.getByRole('button', { name: 'Add channel pool binding' })
  ).toBeEnabled()
  expect(
    screen.queryByRole('button', { expanded: false })
  ).not.toBeInTheDocument()
  expect(screen.queryByRole('button', { name: 'Edit' })).not.toBeInTheDocument()
  expect(
    screen.queryByRole('button', { name: 'Delete' })
  ).not.toBeInTheDocument()
})

test('pool partitions group all resolutions by group and platform while bindings keep natural model and resolution order', async () => {
  vi.mocked(imageRequest).mockResolvedValue(openAIOptions)
  const binding = {
    group: 'default',
    platform: 'openai',
    mode: 'model_resolution',
    model: 'image-2',
    resolution: '2K',
    channel_id: 11,
    priority: 7,
  }
  renderPool([
    {
      ...binding,
      binding_key: 'image-10-1k',
      model: 'image-10',
      resolution: '1K',
    },
    { ...binding, binding_key: 'image-2-10k', resolution: '10K' },
    { ...binding, binding_key: 'image-2-4k', resolution: '4K' },
    { ...binding, binding_key: 'image-2-2k' },
    { ...binding, binding_key: 'image-2-1k', resolution: '1K' },
    {
      ...binding,
      binding_key: 'image-2-2k',
      channel_id: 22,
      priority: 3,
    },
    {
      ...binding,
      binding_key: 'premium-openai',
      group: 'premium',
      resolution: '1K',
    },
    {
      ...binding,
      binding_key: 'default-gemini',
      platform: 'gemini',
    },
    {
      ...binding,
      binding_key: 'model-only',
      mode: 'model',
      resolution: '',
    },
  ])

  const partitions = screen.getAllByRole('button', { expanded: false })
  const expectedOrder = [
    /default.*gemini/,
    /default.*openai/,
    /premium.*openai/,
  ]
  expect(partitions).toHaveLength(expectedOrder.length)
  for (const [index, name] of expectedOrder.entries()) {
    expect(partitions[index]).toHaveAccessibleName(name)
  }
  expect(partitions[1]).not.toHaveTextContent(/All resolutions|\d+K/)
  expect(
    within(partitions[1]).getByLabelText('Pool binding: 6')
  ).toHaveTextContent('6')
  expect(screen.queryByRole('table')).not.toBeInTheDocument()

  const user = userEvent.setup()
  await user.click(partitions[1])
  const modelTable = screen.getByRole('table', {
    name: 'default / openai',
  })
  const rows = within(modelTable).getAllByRole('row').slice(1)
  expect(
    rows.map((row) =>
      within(row)
        .getAllByRole('cell')
        .slice(2, 4)
        .map((cell) => cell.textContent)
    )
  ).toEqual([
    ['image-2', 'All resolutions'],
    ['image-2', '1K'],
    ['image-2', '2K'],
    ['image-2', '4K'],
    ['image-2', '10K'],
    ['image-10', '1K'],
  ])
  expect(
    within(modelTable)
      .getAllByRole('columnheader')
      .map((header) => header.textContent)
  ).toEqual([
    'Media type',
    'Pool binding',
    'Model',
    'Resolution',
    'Channel',
    'Fallback channel',
    'Actions',
  ])

  const mergedRow = rows[2]
  expect(within(mergedRow).getByText('11 (7), 22 (3)')).toBeVisible()

  await user.click(within(mergedRow).getByRole('button', { name: 'Edit' }))
  expect(
    screen.getByRole('dialog', { name: 'Edit channel pool binding' })
  ).toBeVisible()
  expect(screen.getByRole('combobox', { name: 'Model' })).toHaveValue(
    'image-2 · Unavailable'
  )
  expect(
    screen.getByRole('combobox', { name: 'Resolution' })
  ).toHaveTextContent('2K')
  expect(screen.getByRole('spinbutton', { name: 'Weight 11' })).toHaveValue(7)
  expect(screen.getByRole('spinbutton', { name: 'Weight 22' })).toHaveValue(3)
})

test('deleting a resolution binding in a shared partition targets its binding key', async () => {
  vi.mocked(imageRequest).mockResolvedValue(undefined)
  const user = userEvent.setup()
  const { onSuccess } = renderPool([
    {
      ...savedBinding,
      binding_key: 'image-beta-1k',
      mode: 'model_resolution',
      resolution: '1K',
    },
    {
      ...savedBinding,
      binding_key: 'image-beta-2k',
      mode: 'model_resolution',
      resolution: '2K',
    },
  ])
  await user.click(screen.getByRole('button', { name: /premium.*gemini/ }))
  const table = screen.getByRole('table', { name: 'premium / gemini' })
  const row = within(table).getByRole('row', { name: /image-beta 2K/ })

  await user.click(within(row).getByRole('button', { name: 'Delete' }))
  const dialog = screen.getByRole('alertdialog', {
    name: 'Delete channel pool binding',
  })
  expect(dialog).toHaveTextContent('image-beta · 2K')
  await user.click(within(dialog).getByRole('button', { name: 'Delete' }))

  await waitFor(() =>
    expect(imageRequest).toHaveBeenCalledWith(
      '/api/option/images/pool/image-beta-2k',
      'DELETE',
      { expected_ids: [22] }
    )
  )
  expect(imageRequest).not.toHaveBeenCalledWith(
    '/api/option/images/pool/image-beta-1k',
    'DELETE'
  )
  await waitFor(() => expect(onSuccess).toHaveBeenCalledOnce())
})

test('switching platform replaces the selectable models and channels', async () => {
  vi.mocked(imageRequest).mockImplementation(async (url, method) => {
    if (method === 'GET' && url.includes('platform=openai')) {
      return openAIOptions
    }
    if (method === 'GET' && url.includes('platform=gemini')) {
      return geminiOptions
    }
    throw new Error(`Unexpected image request: ${method} ${url}`)
  })
  const user = userEvent.setup()
  renderPool()

  expect(
    screen.queryByRole('combobox', { name: 'Group' })
  ).not.toBeInTheDocument()
  await user.click(
    screen.getByRole('button', { name: 'Add channel pool binding' })
  )
  expect(
    screen.getByRole('dialog', { name: 'Add channel pool binding' })
  ).toBeVisible()
  await user.click(screen.getByRole('combobox', { name: 'Pool binding' }))
  await user.click(screen.getByRole('option', { name: 'Model' }))
  const model = await screen.findByRole('combobox', { name: 'Model' })
  await waitFor(() => expect(model).toBeEnabled())
  await user.click(model)
  await user.click(screen.getByRole('option', { name: 'Image Alpha' }))
  const channels = screen.getByRole('combobox', { name: 'Channels' })
  await user.click(channels)
  await user.click(screen.getByRole('option', { name: '#11 · OpenAI primary' }))
  expect(screen.getAllByText('#11 · OpenAI primary').length).toBeGreaterThan(0)
  await user.keyboard('{Escape}')

  await user.click(screen.getByRole('combobox', { name: 'Platform' }))
  await user.click(screen.getByRole('option', { name: 'gemini' }))

  expect(screen.queryByText('#11 · OpenAI primary')).not.toBeInTheDocument()
  await waitFor(() => expect(model).toBeEnabled())
  await user.click(model)
  expect(
    screen.queryByRole('option', { name: 'Image Alpha' })
  ).not.toBeInTheDocument()
  await user.click(screen.getByRole('option', { name: 'Image Beta' }))
  await user.click(screen.getByRole('combobox', { name: 'Channels' }))
  expect(
    screen.queryByRole('option', { name: '#11 · OpenAI primary' })
  ).not.toBeInTheDocument()
  expect(
    screen.getByRole('option', { name: '#22 · Gemini account' })
  ).toBeVisible()
})

test.each([
  { name: 'weight', priority: 7, weight: 17, expected: 17 },
  { name: 'explicit zero weight', priority: 7, weight: 0, expected: 0 },
  { name: 'legacy priority', priority: 7, weight: undefined, expected: 7 },
  {
    name: 'legacy negative priority',
    priority: -3,
    weight: undefined,
    expected: 0,
  },
])(
  'editing a pool restores $name and saves the explicit weight field',
  async (saved) => {
    vi.mocked(imageRequest).mockImplementation(async (url, method, data) => {
      if (method === 'GET' && url.includes('platform=openai')) {
        return openAIOptions
      }
      if (method === 'GET' && url.includes('platform=gemini')) {
        return geminiOptions
      }
      if (method === 'PUT' && url === '/api/option/images/pool') {
        return data
      }
      throw new Error(`Unexpected image request: ${method} ${url}`)
    })
    const user = userEvent.setup()
    const { onSuccess } = renderPool([
      {
        id: 22,
        binding_key: 'saved-pool',
        group: 'premium',
        platform: 'gemini',
        mode: 'model',
        model: 'image-beta',
        resolution: '',
        channel_id: 22,
        priority: saved.priority,
        weight: saved.weight,
      },
    ])

    await user.click(screen.getByRole('button', { name: /premium.*gemini/ }))
    await user.click(screen.getByRole('button', { name: 'Edit' }))

    await waitFor(() =>
      expect(screen.getByRole('combobox', { name: 'Model' })).toHaveValue(
        'Image Beta'
      )
    )
    expect(screen.getByRole('combobox', { name: 'Group' })).toHaveValue(
      'premium'
    )
    expect(
      screen.getByRole('combobox', { name: 'Platform' })
    ).toHaveTextContent('gemini')
    expect(screen.getByText('#22 · Gemini account')).toBeVisible()
    const weight = screen.getByRole('spinbutton', { name: 'Weight 22' })
    expect(weight).toHaveValue(saved.expected)
    expect(weight).toHaveAttribute('min', '0')
    expect(weight).toHaveAccessibleDescription(
      'Pool weights share traffic proportionally. All zero means equal traffic; otherwise, zero-weight channels are excluded.'
    )
    await user.clear(weight)
    await user.type(weight, '9')

    await user.click(screen.getByRole('button', { name: 'Save' }))

    await waitFor(() =>
      expect(imageRequest).toHaveBeenCalledWith(
        '/api/option/images/pool',
        'PUT',
        {
          expected_ids: [22],
          group: 'premium',
          platform: 'gemini',
          mode: 'model',
          model: 'image-beta',
          resolution: '',
          fallback_channel_id: 0,
          channels: [{ id: 22, weight: 9 }],
        }
      )
    )
    await waitFor(() => expect(onSuccess).toHaveBeenCalledOnce())
    await waitFor(() =>
      expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
    )
  }
)

test.each(['Cancel', 'Escape'])(
  '%s discards pool edits and reopening restores the saved binding',
  async (dismiss) => {
    const user = userEvent.setup()
    renderPool([savedBinding])
    await user.click(screen.getByRole('button', { name: /premium.*gemini/ }))
    const edit = screen.getByRole('button', { name: 'Edit' })
    await user.click(edit)
    const weight = await screen.findByRole('spinbutton', { name: 'Weight 22' })
    await user.clear(weight)
    await user.type(weight, '19')

    if (dismiss === 'Cancel') {
      await user.click(screen.getByRole('button', { name: 'Cancel' }))
    } else {
      await user.keyboard('{Escape}')
    }

    await waitFor(() =>
      expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
    )
    expect(screen.getByRole('cell', { name: '22 (7)' })).toBeVisible()
    await waitFor(() => expect(edit).toHaveFocus())
    expect(
      vi
        .mocked(imageRequest)
        .mock.calls.filter(([, method]) => method === 'PUT')
    ).toHaveLength(0)

    await user.click(edit)
    expect(screen.getByRole('spinbutton', { name: 'Weight 22' })).toHaveValue(7)
    expect(screen.getByRole('combobox', { name: 'Group' })).toHaveValue(
      'premium'
    )
  }
)

test('a failed pool save keeps the dialog and draft available for retry', async () => {
  const user = userEvent.setup()
  const { onSuccess } = renderPool([savedBinding])
  await user.click(screen.getByRole('button', { name: /premium.*gemini/ }))
  await user.click(screen.getByRole('button', { name: 'Edit' }))
  const weight = screen.getByRole('spinbutton', { name: 'Weight 22' })
  await user.clear(weight)
  await user.type(weight, '19')
  await waitFor(() =>
    expect(screen.getByRole('button', { name: 'Save' })).toBeEnabled()
  )
  vi.mocked(imageRequest).mockRejectedValueOnce(new Error('Pool save failed'))

  await user.click(screen.getByRole('button', { name: 'Save' }))

  await waitFor(() =>
    expect(toast.error).toHaveBeenCalledWith('Pool save failed')
  )
  expect(
    screen.getByRole('dialog', { name: 'Edit channel pool binding' })
  ).toBeVisible()
  expect(weight).toHaveValue(19)
  expect(onSuccess).not.toHaveBeenCalled()
  expect(screen.getByRole('button', { name: 'Save' })).toBeEnabled()
  await user.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() =>
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  )
  expect(onSuccess).toHaveBeenCalledOnce()
})

test('a pending pool save blocks dismissal and duplicate submissions until it succeeds', async () => {
  const user = userEvent.setup()
  let finish: () => void = () => undefined
  const pending = new Promise<void>((resolve) => {
    finish = resolve
  })
  const { onSuccess } = renderPool([savedBinding])
  await user.click(screen.getByRole('button', { name: /premium.*gemini/ }))
  await user.click(screen.getByRole('button', { name: 'Edit' }))
  const save = screen.getByRole('button', { name: 'Save' })
  await waitFor(() => expect(save).toBeEnabled())
  vi.mocked(imageRequest).mockImplementationOnce(() => pending)

  await user.click(save)

  await waitFor(() => expect(save).toBeDisabled())
  expect(save).toHaveAttribute('aria-busy', 'true')
  expect(screen.getByRole('button', { name: 'Cancel' })).toBeDisabled()
  expect(
    screen.getByRole('combobox', { name: 'Fallback channel' })
  ).toBeDisabled()
  await user.keyboard('{Escape}')
  expect(
    screen.getByRole('dialog', { name: 'Edit channel pool binding' })
  ).toBeVisible()
  await user.click(save)
  expect(
    vi.mocked(imageRequest).mock.calls.filter(([, method]) => method === 'PUT')
  ).toHaveLength(1)
  finish()
  await waitFor(() =>
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  )
  expect(onSuccess).toHaveBeenCalledOnce()
})

test('copying a binding into another group replaces choices and preserves the source', async () => {
  vi.mocked(imageRequest).mockImplementation(async (url, method, data) => {
    if (method === 'GET' && url.includes('group=default')) return openAIOptions
    if (method === 'GET' && url.includes('group=premium')) return geminiOptions
    if (method === 'PUT' && url === '/api/option/images/pool') return data
    throw new Error(`Unexpected image request: ${method} ${url}`)
  })
  const user = userEvent.setup()
  renderPool([{ ...savedBinding, is_fallback: true }])
  await user.click(screen.getByRole('button', { name: /premium.*gemini/ }))
  await user.click(screen.getByRole('button', { name: 'Edit' }))
  await waitFor(() =>
    expect(screen.getByRole('combobox', { name: 'Model' })).toHaveValue(
      'Image Beta'
    )
  )
  const group = screen.getByRole('combobox', { name: 'Group' })
  expect(group).toBeDisabled()
  expect(screen.getByRole('combobox', { name: 'Platform' })).toBeDisabled()
  expect(screen.getByRole('combobox', { name: 'Pool binding' })).toBeDisabled()
  expect(screen.getByRole('combobox', { name: 'Model' })).toBeDisabled()
  await user.click(screen.getByRole('button', { name: 'Copy binding' }))
  expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled()
  expect(screen.getByRole('alert')).toHaveTextContent(
    'A binding already exists for this target. Edit that binding instead.'
  )
  await user.click(group)
  await user.clear(group)
  await user.type(group, 'default')
  expect(await screen.findByRole('option', { name: 'default' })).toBeVisible()
  await user.keyboard('{ArrowDown}{Enter}')

  expect(group).toHaveValue('default')
  const model = screen.getByRole('combobox', { name: 'Model' })
  expect(model).toHaveValue('')
  expect(
    screen.queryByRole('spinbutton', { name: 'Weight 22' })
  ).not.toBeInTheDocument()
  expect(screen.getByRole('combobox', { name: 'Channels' })).toBeDisabled()
  expect(
    screen.getByRole('combobox', { name: 'Fallback channel' })
  ).toHaveTextContent('Not configured')
  await waitFor(() => expect(model).toBeEnabled())
  await user.click(model)
  expect(
    screen.queryByRole('option', { name: 'Image Beta' })
  ).not.toBeInTheDocument()
  await user.click(screen.getByRole('option', { name: 'Image Alpha' }))
  await user.click(screen.getByRole('combobox', { name: 'Channels' }))
  expect(
    screen.queryByRole('option', { name: '#22 · Gemini account' })
  ).not.toBeInTheDocument()
  await user.click(screen.getByRole('option', { name: '#11 · OpenAI primary' }))
  await user.keyboard('{Escape}')
  expect(screen.getByRole('spinbutton', { name: 'Weight 11' })).toHaveValue(0)
  await user.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() =>
    expect(imageRequest).toHaveBeenCalledWith(
      '/api/option/images/pool',
      'PUT',
      {
        expected_ids: [],
        group: 'default',
        platform: 'gemini',
        mode: 'model',
        model: 'image-alpha',
        resolution: '',
        fallback_channel_id: 0,
        channels: [{ id: 11, weight: 0 }],
      }
    )
  )
})

test('reopening a closed binding submits the original placeholder row ID for concurrency protection', async () => {
  const user = userEvent.setup()
  renderPool([{ ...savedBinding, id: 50, channel_id: 0 }])
  await user.click(screen.getByRole('button', { name: /premium.*gemini/ }))
  await user.click(screen.getByRole('button', { name: 'Edit' }))
  expect(screen.getByRole('status')).toHaveTextContent(
    'Saving an empty channel list closes this binding to new requests.'
  )
  const channels = screen.getByRole('combobox', { name: 'Channels' })
  await waitFor(() => expect(channels).toBeEnabled())
  await user.click(channels)
  await user.click(screen.getByRole('option', { name: '#22 · Gemini account' }))
  await user.keyboard('{Escape}')
  await user.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() =>
    expect(imageRequest).toHaveBeenCalledWith(
      '/api/option/images/pool',
      'PUT',
      expect.objectContaining({
        expected_ids: [50],
        channels: [{ id: 22, weight: 0 }],
      })
    )
  )
})

test('copying a pool to mixed scheduling preserves channels and weights without replacing the original binding', async () => {
  vi.mocked(imageRequest).mockImplementation(async (url, method, data) => {
    if (method === 'GET') return geminiOptions
    if (method === 'PUT') return data
    throw new Error(`Unexpected image request: ${method} ${url}`)
  })
  const user = userEvent.setup()
  renderPool([{ ...savedBinding, platform: 'newapi', is_fallback: true }])
  await user.click(screen.getByRole('button', { name: /premium.*newapi/ }))
  await user.click(screen.getByRole('button', { name: 'Edit' }))
  await user.click(screen.getByRole('button', { name: 'Copy binding' }))
  await user.click(screen.getByRole('combobox', { name: 'Platform' }))
  await user.click(screen.getByRole('option', { name: 'Mixed scheduling' }))
  await waitFor(() =>
    expect(screen.getByRole('button', { name: 'Save' })).toBeEnabled()
  )
  expect(screen.getByRole('spinbutton', { name: 'Weight 22' })).toHaveValue(7)
  expect(screen.getByRole('combobox', { name: 'Model' })).toHaveValue(
    'Image Beta'
  )
  await user.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() =>
    expect(imageRequest).toHaveBeenCalledWith(
      '/api/option/images/pool',
      'PUT',
      {
        expected_ids: [],
        group: 'premium',
        platform: 'mixed',
        media_type: 'image',
        mode: 'model',
        model: 'image-beta',
        resolution: '',
        fallback_channel_id: 22,
        channels: [{ id: 22, weight: 7 }],
      }
    )
  )
})

test('a zero-weight pool member can be selected as fallback without adding other available channels', async () => {
  vi.mocked(imageRequest).mockImplementation(async (_url, method, data) => {
    if (method === 'GET') {
      return {
        models: [
          { id: 'image-beta', label: 'Image Beta', channel_ids: [22, 23] },
        ],
        channels: [
          { id: 22, name: 'Gemini account' },
          { id: 23, name: 'Unselected account' },
        ],
      }
    }
    return data
  })
  const user = userEvent.setup()
  renderPool([{ ...savedBinding, weight: 0 }])
  await user.click(screen.getByRole('button', { name: /premium.*gemini/ }))
  await user.click(screen.getByRole('button', { name: 'Edit' }))
  const fallback = screen.getByRole('combobox', { name: 'Fallback channel' })
  await waitFor(() => expect(fallback).toBeEnabled())
  expect(fallback).toHaveTextContent('Not configured')
  await user.click(fallback)
  expect(
    screen.queryByRole('option', { name: '#23 · Unselected account' })
  ).not.toBeInTheDocument()
  await user.click(screen.getByRole('option', { name: '#22 · Gemini account' }))
  await user.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() =>
    expect(imageRequest).toHaveBeenCalledWith(
      '/api/option/images/pool',
      'PUT',
      expect.objectContaining({
        fallback_channel_id: 22,
        channels: [{ id: 22, weight: 0 }],
      })
    )
  )
})

test.each(['clear selection', 'remove member'])(
  '%s clears the saved fallback and submits an explicit zero',
  async (action) => {
    const user = userEvent.setup()
    renderPool([{ ...savedBinding, is_fallback: true }])
    await user.click(screen.getByRole('button', { name: /premium.*gemini/ }))
    expect(screen.getByRole('cell', { name: '#22' })).toBeVisible()
    await user.click(screen.getByRole('button', { name: 'Edit' }))
    const fallback = screen.getByRole('combobox', { name: 'Fallback channel' })
    await waitFor(() =>
      expect(fallback).toHaveTextContent('#22 · Gemini account')
    )
    if (action === 'clear selection') {
      await user.click(fallback)
      await user.click(screen.getByRole('option', { name: 'Not configured' }))
    } else {
      await user.click(screen.getByRole('combobox', { name: 'Channels' }))
      await user.click(
        screen.getByRole('option', { name: '#22 · Gemini account' })
      )
      await user.keyboard('{Escape}')
      expect(fallback).toBeDisabled()
    }
    expect(fallback).toHaveTextContent('Not configured')
    await user.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() =>
      expect(imageRequest).toHaveBeenCalledWith(
        '/api/option/images/pool',
        'PUT',
        expect.objectContaining({
          fallback_channel_id: 0,
          channels: action === 'clear selection' ? [{ id: 22, weight: 7 }] : [],
        })
      )
    )
  }
)

test('an unavailable fallback remains visible and prevents saving until its invalid member is removed', async () => {
  vi.mocked(imageRequest).mockImplementation(async (_url, method, data) => {
    if (method === 'GET') return geminiOptions
    return data
  })
  const user = userEvent.setup()
  renderPool([
    savedBinding,
    { ...savedBinding, id: 23, channel_id: 23, is_fallback: true },
  ])
  await user.click(screen.getByRole('button', { name: /premium.*gemini/ }))
  await user.click(screen.getByRole('button', { name: 'Edit' }))
  const fallback = screen.getByRole('combobox', { name: 'Fallback channel' })
  await waitFor(() => expect(fallback).toBeEnabled())
  expect(fallback).toHaveTextContent('#23 · Unavailable')
  await user.click(screen.getByRole('button', { name: 'Save' }))
  expect(await screen.findByRole('alert')).toHaveTextContent(
    'Invalid channel IDs'
  )
  expect(
    vi.mocked(imageRequest).mock.calls.filter(([, method]) => method === 'PUT')
  ).toHaveLength(0)
  await user.click(screen.getByRole('combobox', { name: 'Channels' }))
  await user.click(screen.getByRole('option', { name: '#23 · Unavailable' }))
  await user.keyboard('{Escape}')
  expect(fallback).toHaveTextContent('Not configured')
  await user.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() =>
    expect(imageRequest).toHaveBeenCalledWith(
      '/api/option/images/pool',
      'PUT',
      expect.objectContaining({
        fallback_channel_id: 0,
        channels: [{ id: 22, weight: 7 }],
      })
    )
  )
})

test('read-only configuration shows the saved fallback with selection and saving disabled', async () => {
  const user = userEvent.setup()
  renderPool([{ ...savedBinding, is_fallback: true }], false)
  await user.click(screen.getByRole('button', { name: /premium.*gemini/ }))
  await user.click(screen.getByRole('button', { name: 'Edit' }))
  const fallback = screen.getByRole('combobox', { name: 'Fallback channel' })
  await waitFor(() =>
    expect(fallback).toHaveTextContent('#22 · Gemini account')
  )
  expect(fallback).toBeDisabled()
  expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled()
})

test('a rejected fallback save shows the translated server error and keeps the fallback draft', async () => {
  const user = userEvent.setup()
  renderPool([{ ...savedBinding, is_fallback: true }])
  await user.click(screen.getByRole('button', { name: /premium.*gemini/ }))
  await user.click(screen.getByRole('button', { name: 'Edit' }))
  await waitFor(() =>
    expect(screen.getByRole('button', { name: 'Save' })).toBeEnabled()
  )
  const errorKey = 'Fallback channel must belong to the channel pool'
  const translation = '兜底渠道必须属于当前渠道池'
  i18next.addResourceBundle('pool-smoke', 'translation', {
    [errorKey]: translation,
  })
  await act(async () => {
    await i18next.changeLanguage('pool-smoke')
  })
  try {
    vi.mocked(imageRequest).mockRejectedValueOnce(new Error(errorKey))
    await user.click(screen.getByRole('button', { name: 'Save' }))
    expect(await screen.findByRole('alert')).toHaveTextContent(translation)
    expect(toast.error).toHaveBeenCalledWith(translation)
    expect(
      screen.getByRole('combobox', { name: 'Fallback channel' })
    ).toHaveTextContent('#22 · Gemini account')
    expect(screen.getByRole('button', { name: 'Save' })).toBeEnabled()
  } finally {
    await act(async () => {
      await i18next.changeLanguage('en')
    })
    i18next.removeResourceBundle('pool-smoke', 'translation')
  }
})

test('new pool fallback selection waits for candidates and accepts a pool member through the keyboard', async () => {
  let resolveOptions: (value: typeof openAIOptions) => void = () => undefined
  const pending = new Promise<typeof openAIOptions>((resolve) => {
    resolveOptions = resolve
  })
  vi.mocked(imageRequest).mockImplementation(async (_url, method, data) =>
    method === 'GET' ? pending : data
  )
  const user = userEvent.setup()
  renderPool()
  await user.click(
    screen.getByRole('button', { name: 'Add channel pool binding' })
  )
  const fallback = screen.getByRole('combobox', { name: 'Fallback channel' })
  expect(fallback).toBeDisabled()
  expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled()
  await act(async () => {
    resolveOptions(openAIOptions)
  })
  const channels = await screen.findByRole('combobox', { name: 'Channels' })
  await waitFor(() => expect(channels).toBeEnabled())
  expect(fallback).toBeDisabled()
  await user.click(channels)
  await user.click(screen.getByRole('option', { name: '#11 · OpenAI primary' }))
  await user.keyboard('{Escape}')
  fallback.focus()
  await user.keyboard('{Enter}{ArrowDown}{Enter}')
  expect(fallback).toHaveTextContent('#11 · OpenAI primary')
  await user.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() =>
    expect(imageRequest).toHaveBeenCalledWith(
      '/api/option/images/pool',
      'PUT',
      expect.objectContaining({
        expected_ids: [],
        fallback_channel_id: 11,
        channels: [{ id: 11, weight: 0 }],
      })
    )
  )
})

test('refreshed candidates mark a removed fallback unavailable without silently clearing the draft', async () => {
  const user = userEvent.setup()
  const { queryClient } = renderPool([{ ...savedBinding, is_fallback: true }])
  await user.click(screen.getByRole('button', { name: /premium.*gemini/ }))
  await user.click(screen.getByRole('button', { name: 'Edit' }))
  const fallback = screen.getByRole('combobox', { name: 'Fallback channel' })
  await waitFor(() =>
    expect(fallback).toHaveTextContent('#22 · Gemini account')
  )
  vi.mocked(imageRequest).mockImplementation(async (_url, method, data) => {
    if (method === 'GET') {
      return {
        models: [{ id: 'image-beta', label: 'Image Beta', channel_ids: [23] }],
        channels: [{ id: 23, name: 'Replacement' }],
      }
    }
    return data
  })
  await act(async () => {
    await queryClient.invalidateQueries({ queryKey: ['image-pool-options'] })
  })
  await waitFor(() => expect(fallback).toHaveTextContent('#22 · Unavailable'))
  await user.click(screen.getByRole('button', { name: 'Save' }))
  expect(await screen.findByRole('alert')).toHaveTextContent(
    'Invalid channel IDs'
  )
  expect(
    vi.mocked(imageRequest).mock.calls.filter(([, method]) => method === 'PUT')
  ).toHaveLength(0)
})

test('mixed image and video bindings with one model edit separate media targets', async () => {
  vi.mocked(imageRequest).mockImplementation(async (url, method, data) => {
    if (method === 'GET' && url.includes('platform=mixed')) {
      return {
        models: [
          {
            id: 'shared-model',
            label: 'Shared model',
            media_types: ['video'],
            channel_ids: [72],
          },
        ],
        channels: [{ id: 72, name: 'Video supplier' }],
      }
    }
    if (method === 'PUT') return data
    throw new Error(`Unexpected request: ${method} ${url}`)
  })
  renderPool([
    {
      id: 101,
      binding_key: 'image-key',
      group: 'default',
      platform: 'mixed',
      media_type: 'image',
      mode: 'model',
      model: 'shared-model',
      resolution: '',
      channel_id: 71,
      priority: 2,
    },
    {
      id: 102,
      binding_key: 'video-key',
      group: 'default',
      platform: 'mixed',
      media_type: 'video',
      mode: 'model',
      model: 'shared-model',
      resolution: '',
      channel_id: 72,
      priority: 3,
    },
  ])
  const user = userEvent.setup()
  await user.click(
    screen.getByRole('button', { name: /default.*Mixed scheduling/ })
  )
  const videoRow = screen.getByRole('row', { name: /Video.*shared-model/ })
  await user.click(within(videoRow).getByRole('button', { name: 'Edit' }))
  await waitFor(() =>
    expect(screen.getByRole('button', { name: 'Save' })).toBeEnabled()
  )
  expect(imageRequest).toHaveBeenCalledWith(
    expect.stringContaining('media_type=video'),
    'GET',
    undefined,
    expect.any(AbortSignal)
  )
  expect(screen.getByRole('combobox', { name: 'Media type' })).toBeDisabled()
  await user.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() =>
    expect(imageRequest).toHaveBeenCalledWith(
      '/api/option/images/pool',
      'PUT',
      expect.objectContaining({
        expected_ids: [102],
        media_type: 'video',
        channels: [{ id: 72, weight: 3 }],
      })
    )
  )
})

test('selecting Audio creates a model-only Drama pool with the chosen weight', async () => {
  vi.mocked(imageRequest).mockImplementation(async (url, method, data) => {
    if (method === 'GET' && url.includes('media_type=audio')) {
      return {
        models: [
          {
            id: 'seed-audio-1.5',
            label: 'seed-audio-1.5',
            media_types: ['audio'],
            channel_ids: [22],
          },
        ],
        channels: [{ id: 22, name: 'Drama' }],
      }
    }
    if (method === 'PUT') return data
    return openAIOptions
  })
  const user = userEvent.setup()
  renderPool()
  await user.click(
    screen.getByRole('button', { name: 'Add channel pool binding' })
  )
  await user.click(screen.getByRole('combobox', { name: 'Platform' }))
  await user.click(screen.getByRole('option', { name: 'Mixed scheduling' }))
  await user.click(screen.getByRole('combobox', { name: 'Media type' }))
  await user.click(screen.getByRole('option', { name: 'Audio' }))
  const binding = screen.getByRole('combobox', { name: 'Pool binding' })
  expect(binding).toBeDisabled()
  expect(binding).toHaveTextContent('Model')
  expect(
    screen.queryByRole('combobox', { name: 'Resolution' })
  ).not.toBeInTheDocument()
  expect(
    screen.queryByRole('combobox', { name: 'Fallback channel' })
  ).not.toBeInTheDocument()

  const model = screen.getByRole('combobox', { name: 'Model' })
  await waitFor(() => expect(model).toBeEnabled())
  await user.click(model)
  await user.click(
    screen.getByRole('option', { name: 'seed-audio-1.5 · Audio' })
  )
  await user.click(screen.getByRole('combobox', { name: 'Channels' }))
  await user.click(screen.getByRole('option', { name: '#22 · Drama' }))
  await user.keyboard('{Escape}')
  const weight = screen.getByRole('spinbutton', { name: 'Weight 22' })
  await user.clear(weight)
  await user.type(weight, '100')
  await user.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() =>
    expect(imageRequest).toHaveBeenCalledWith(
      '/api/option/images/pool',
      'PUT',
      expect.objectContaining({
        platform: 'mixed',
        media_type: 'audio',
        mode: 'model',
        model: 'seed-audio-1.5',
        resolution: '',
        channels: [{ id: 22, weight: 100 }],
      })
    )
  )
})
