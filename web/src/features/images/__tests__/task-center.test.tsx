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
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import i18next from 'i18next'
import { toast, Toaster } from 'sonner'
import { afterEach, assert, beforeEach, expect, test, vi } from 'vitest'

import { getApiKeys } from '@/features/keys/api'
import { ImageDialog } from '@/features/usage-logs/components/dialogs/image-dialog'
import en from '@/i18n/locales/en.json'
import fr from '@/i18n/locales/fr.json'
import ja from '@/i18n/locales/ja.json'
import ru from '@/i18n/locales/ru.json'
import viLocale from '@/i18n/locales/vi.json'
import zhTW from '@/i18n/locales/zh-TW.json'
import zh from '@/i18n/locales/zh.json'
import { formatTimestampToDate } from '@/lib/format'
import { useAuthStore } from '@/stores/auth-store'
import { useSystemConfigStore } from '@/stores/system-config-store'

import {
  getImageTask,
  getImageReliability,
  getImageRetainedRequest,
  getMediaTaskRetestOptions,
  retestMediaTask,
  getImageTasks,
  getMediaTaskPlatforms,
  imageBlob,
  authenticatedMediaBlob,
  imageRequest,
} from '../api'
import { ImageResults } from '../components/image-results'
import { ImageTaskDetails } from '../components/image-task-details'
import { ImageTaskNotice } from '../components/image-task-notice'
import { MediaTaskRetest } from '../components/media-task-retest'
import {
  formatImageTaskElapsedTime,
  imageTaskCanResume,
  imageTaskIssue,
  imageTaskProgress,
  imageTaskResultExpired,
  imageTaskSuccessRate,
  imageTaskUpstreamProgress,
} from '../lib/task-presentation'
import { ImageTaskCenter } from '../task-center'
import type {
  ImageTask,
  ImageTaskDetail,
  ImageReliabilityStats,
} from '../types'

vi.mock('../api', () => ({
  mediaTasksPath: (admin: boolean) =>
    `/api/${admin ? 'admin' : 'user'}/media-tasks`,
  imageTasksPath: (admin: boolean) =>
    `/api/${admin ? 'admin' : 'user'}/async-image-tasks`,
  imageBlob: vi.fn(),
  authenticatedMediaBlob: vi.fn(),
  getImageTasks: vi.fn(),
  getMediaTaskPlatforms: vi.fn(),
  getImageTask: vi.fn(),
  getImageReliability: vi.fn(),
  getImageRetainedRequest: vi.fn(),
  getMediaTaskRetestOptions: vi.fn(),
  retestMediaTask: vi.fn(),
  imageRequest: vi.fn(),
}))
vi.mock('@/features/keys/api', () => ({ getApiKeys: vi.fn() }))
vi.mock('@/lib/lobe-icon', () => ({
  getLobeIcon: () => null,
}))
vi.mock('@lobehub/icons', () => ({}))
const clients: QueryClient[] = []
const task: ImageTask = {
  id: 'asyncimg_display_contract',
  task_id: 'asyncimg_display_contract',
  platform: 'openai',
  protocol: 'bb',
  model: 'gpt-image-2.5-flare',
  request_type: 'image_to_image',
  status: 'invoking',
  billing_status: 'pending',
  progress: 20,
  image_count: 1,
  result_count: 0,
  cost: 0,
  prompt_summary: 'A futuristic city',
  requested_size: '2048x1186',
  requested_resolution: '2K',
  actual_size: '',
  aspect_ratio: '16:9',
  group: 'Creative group',
  api_key_id: 201,
  api_key_name: 'Studio key',
  user_name: 'Creative account',
  channel_name: 'Sunburst upstream',
  storage_providers: [],
  user_id: 101,
  channel_id: 301,
  attempts: 'secret-fingerprint-canary',
  reference_urls:
    '["https://example.com/reference.png","https://example.com/reference-2.png","data:image/png;base64,abc"]',
  attempt_history: [
    {
      channel_name: 'Previous upstream',
      key_index: 2,
      started_at: 1789600001,
      finished_at: 1789600009,
      dispatched: true,
      reference_mode: 'local',
      error_code: 503,
      http_status: 503,
      error_message: 'Upstream image service temporarily unavailable',
    },
  ],
  retry_count: 1,
  created_at: 1789600000,
  started_at: 1789600001,
  finished_at: 0,
  expires_at: Math.floor(Date.now() / 1000) + 86400,
  next_attempt_at: 0,
  error_code: '',
  error_message: '',
  can_resume: false,
  can_terminate: true,
}
const detail: ImageTaskDetail = {
  task,
  results: [
    {
      id: 1,
      image_index: 0,
      width: 2048,
      height: 1186,
      content_type: 'image/png',
      byte_size: 1048576,
      checksum: '',
      view_url:
        '/api/admin/async-image-tasks/asyncimg_display_contract/results/0/view',
      url: 'https://example.com/result.png',
      expires_at: 1789686400,
    },
  ],
  events: [
    {
      id: 1,
      event_type: 'queued',
      status: 'queued',
      message: 'admin-only-event-canary',
      created_at: 1789600000,
    },
  ],
}

test('administrator recovery statistics use the full filter scope and keep unavailable rates unknown', async () => {
  const totals: ImageReliabilityStats = {
    total: 20,
    succeeded: 9,
    failed: 2,
    expired: 1,
    execution_unknown: 3,
    pending: 3,
    postprocess_pending: 1,
    admin_terminated: 1,
    audited_tasks: 12,
    final_success: { succeeded: 9, resolved: 12, percent: 75 },
    first_submission_success: { succeeded: 3, resolved: 12, percent: 25 },
    retry_recovery: { succeeded: 6, resolved: 9, percent: 66.7 },
    account_switch_recovery: { succeeded: 0, resolved: 0, percent: null },
    local_fallback_recovery: { succeeded: 0, resolved: 0, percent: null },
  }
  vi.mocked(getImageReliability).mockResolvedValue({ totals, groups: [] })
  mount(<ImageTaskCenter admin />)
  const user = userEvent.setup()
  expect(getImageReliability).not.toHaveBeenCalled()
  await user.click(
    screen.getByRole('button', { name: 'Image retry recovery statistics' })
  )
  const region = await screen.findByRole('region', {
    name: 'Image retry recovery statistics',
  })
  expect(await within(region).findByText('75.0% (9/12)')).toBeVisible()
  expect(within(region).getAllByText('— (0/0)')).toHaveLength(2)
  const params = vi.mocked(getImageReliability).mock.calls[0]?.[0]
  expect(params?.has('page')).toBe(false)
  expect(params?.has('page_size')).toBe(false)
  expect(params?.get('start_date')).toBeTruthy()
  expect(params?.get('end_date')).toBeTruthy()
  expect(region).toHaveTextContent('Unknown: 3')
  expect(region).toHaveTextContent('Manually terminated: 1')
})

test.each([true, false])(
  'retained failure diagnostics require administrator expansion (admin=%s)',
  async (admin) => {
    const until = Math.floor(Date.now() / 1000) + 3600
    const prompt = `${'x'.repeat(160)}\nFull prompt beyond the preview`
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      results: [],
      task: {
        ...task,
        status: 'failed',
        retained_request_available: true,
        request_retain_until: until,
        can_retest: true,
        retest_retain_until: until,
        retry_decision: {
          version: 1,
          stage: 'submit',
          action: 'stop',
          reason: 'invalid_input',
          rule: 'upstream_failed',
          used: 0,
          limit: 0,
          total_used: 0,
          total_limit: 16,
          recorded_at: 1,
        },
      },
    })
    vi.mocked(getImageRetainedRequest)
      .mockRejectedValueOnce(new Error('Retained request unavailable'))
      .mockResolvedValue({
        task_id: task.id,
        retain_until: until,
        request: {
          model: task.model,
          prompt,
          prompt_characters: prompt.length,
          prompt_bytes: prompt.length,
          prompt_truncated: false,
          platform: 'openai',
          kind: 'text_to_image',
          count: 1,
          size: '1K',
          resolution: '1K',
          aspect_ratio: '1:1',
          reference_count: 0,
        },
      })
    mount(
      <ImageTaskDetails
        id={task.id}
        admin={admin}
        userId={101}
        onClose={vi.fn()}
        canManage={false}
        onManage={vi.fn()}
        onRetestAccepted={vi.fn()}
      />
    )
    expect(await screen.findByText('Invalid input parameters')).toBeVisible()
    expect(
      screen.queryByRole('button', { name: 'Retest' })
    ).not.toBeInTheDocument()
    expect(getApiKeys).not.toHaveBeenCalled()
    expect(getImageRetainedRequest).not.toHaveBeenCalled()
    const toggle = screen.queryByRole('button', {
      name: 'View full prompt',
    })
    if (!admin) {
      expect(toggle).not.toBeInTheDocument()
      return
    }
    const user = userEvent.setup()
    await user.click(screen.getByRole('button', { name: 'View full prompt' }))
    expect(
      await screen.findByText('Retained request unavailable')
    ).toBeVisible()
    await user.click(screen.getByRole('button', { name: 'Retry' }))
    expect((await screen.findByLabelText('Full prompt')).textContent).toBe(
      prompt
    )
    expect(
      screen.getByLabelText('Retained request diagnostics')
    ).not.toHaveTextContent('Full prompt beyond the preview')
    expect(getImageRetainedRequest).toHaveBeenCalledWith(
      task.id,
      expect.any(AbortSignal)
    )
    await user.click(screen.getByRole('button', { name: 'View full prompt' }))
    expect(screen.queryByLabelText('Full prompt')).not.toBeInTheDocument()
    await waitFor(() =>
      expect(
        clients.at(-1)?.getQueryData(['image-retained-request', 101, task.id])
      ).toBeUndefined()
    )
  }
)

const operatorKey = {
  id: 456,
  name: 'Operator key',
  key: 'masked',
  status: 1,
  remain_quota: 500_000,
  used_quota: 0,
  unlimited_quota: false,
  expired_time: -1,
  created_time: 1,
  accessed_time: 0,
  group: '',
  auto_groups: null,
  cross_group_retry: false,
  model_limits_enabled: false,
  model_limits: '',
  allow_ips: '',
}

test.each(['image', 'video'] as const)(
  'submits a failed %s as a new task with the operating account key',
  async (mediaType) => {
    const failedTask: ImageTask = {
      ...task,
      media_type: mediaType,
      status: 'failed',
      can_terminate: false,
      can_retest: true,
      retest_retain_until: Math.floor(Date.now() / 1000) + 3600,
    }
    const newTaskId = 'task_new_retest'
    const publicModel = mediaType === 'image' ? 'public-image' : 'public-video'
    const upstreamModel =
      mediaType === 'image' ? 'upstream-image' : 'upstream-video'
    const originalChannel = { id: 97, name: 'Last dispatched channel' }
    vi.mocked(getImageTask).mockImplementation(async (_admin, id) => ({
      ...detail,
      results: [],
      task:
        id === task.id
          ? failedTask
          : {
              ...task,
              id,
              task_id: id,
              media_type: mediaType,
              status: 'queued',
            },
    }))
    vi.mocked(getApiKeys).mockImplementation(async (params) => ({
      success: true,
      data: {
        total: mediaType === 'image' ? 101 : 1,
        page: params?.p || 1,
        page_size: 100,
        items:
          mediaType === 'image' && params?.p === 1
            ? [{ ...operatorKey, id: 123, name: 'Disabled key', status: 2 }]
            : [operatorKey],
      },
    }))
    vi.mocked(getMediaTaskRetestOptions).mockResolvedValue({
      original_channel_id: originalChannel.id,
      original_channel_name: originalChannel.name,
      original_model: publicModel,
      channels: [
        {
          ...originalChannel,
          models: [{ model: publicModel, upstream_model: upstreamModel }],
        },
      ],
      auto_models: [{ model: publicModel }],
    })
    vi.mocked(retestMediaTask).mockClear().mockResolvedValue({
      task_id: newTaskId,
      media_type: mediaType,
    })
    if (mediaType === 'image') {
      vi.mocked(retestMediaTask).mockRejectedValueOnce(
        new Error('source media error', {
          cause: { code: 'reference_unavailable' },
        })
      )
    }
    const user = userEvent.setup()
    mount(<ImageTaskCenter admin />)
    await user.click(await screen.findByRole('button', { name: task.id }))
    const details = await screen.findByRole('dialog', {
      name: 'Media task details',
    })
    await user.click(
      await within(details).findByRole('button', { name: 'Retest' })
    )
    const confirm = await screen.findByRole('alertdialog', {
      name: 'Retest failed task',
    })
    expect(await within(confirm).findByText('Operator key')).toBeVisible()
    expect(await within(confirm).findByLabelText('Channel')).toHaveValue(
      originalChannel.name
    )
    expect(within(confirm).getByLabelText('Model')).toHaveValue(
      `${publicModel} (${upstreamModel})`
    )
    expect(getMediaTaskRetestOptions).toHaveBeenCalledWith(
      task.id,
      operatorKey.id,
      expect.any(AbortSignal)
    )
    expect(retestMediaTask).not.toHaveBeenCalled()
    const submit = within(confirm).getByRole('button', { name: 'Retest' })
    await user.click(submit)
    if (mediaType === 'image') {
      expect(await within(confirm).findByRole('alert')).toHaveTextContent(
        'An original reference could not be retrieved for retest.'
      )
      await user.click(submit)
      expect(vi.mocked(retestMediaTask).mock.calls[0]).toEqual(
        vi.mocked(retestMediaTask).mock.calls[1]
      )
    }
    expect(await screen.findByText(newTaskId)).toBeVisible()
    expect(retestMediaTask).toHaveBeenLastCalledWith(
      task.id,
      456,
      expect.any(String),
      { channel_id: originalChannel.id, model: publicModel }
    )
  }
)

test('requires a compatible explicit choice when the original channel is disabled and refreshes after an API key change', async () => {
  const failedTask: ImageTask = {
    ...task,
    status: 'failed',
    can_retest: true,
    retest_retain_until: Math.floor(Date.now() / 1000) + 3600,
  }
  const alternateKey = { ...operatorKey, id: 789, name: 'Restricted key' }
  vi.mocked(getApiKeys).mockResolvedValue({
    success: true,
    data: {
      total: 2,
      page: 1,
      page_size: 100,
      items: [operatorKey, alternateKey],
    },
  })
  vi.mocked(getMediaTaskRetestOptions).mockImplementation(
    async (_id, tokenId) => ({
      original_channel_id: 10,
      original_channel_name: 'Retired channel',
      original_model: 'public-image',
      original_unavailable_code: 'channel_disabled',
      channels: [
        {
          id: 11,
          name: 'Backup channel',
          models: [
            {
              model:
                tokenId === operatorKey.id
                  ? 'public-image'
                  : 'replacement-image',
            },
          ],
        },
      ],
      auto_models: [{ model: 'replacement-image' }],
    })
  )
  vi.mocked(retestMediaTask).mockClear().mockResolvedValue({
    task_id: 'asyncimg_retested',
    media_type: 'image',
  })
  const accepted = vi.fn()
  const user = userEvent.setup()
  mount(
    <MediaTaskRetest
      task={failedTask}
      userId={101}
      now={0}
      onAccepted={accepted}
    />
  )
  await user.click(screen.getByRole('button', { name: 'Retest' }))
  const dialog = within(await screen.findByRole('alertdialog'))
  const submit = dialog.getByRole('button', { name: 'Retest' })
  const key = dialog.getByLabelText('API Key')
  await user.click(key)
  await user.click(
    await screen.findByRole('option', { name: operatorKey.name })
  )
  expect(
    await dialog.findByText(/Retired channel, public-image/)
  ).toHaveTextContent('Channel is disabled')
  const channel = dialog.getByLabelText('Channel')
  expect(channel).toHaveValue('')
  expect(submit).toBeDisabled()
  await user.type(channel, 'Back')
  await user.keyboard('{ArrowDown}{Enter}')
  expect(channel).toHaveValue('Backup channel')
  const model = dialog.getByLabelText('Model')
  expect(model).toHaveValue('public-image')
  expect(submit).toBeEnabled()
  await user.click(key)
  await user.click(
    await screen.findByRole('option', { name: alternateKey.name })
  )
  await waitFor(() => expect(model).toHaveValue(''))
  expect(channel).toHaveValue('Backup channel')
  expect(submit).toBeDisabled()
  await user.type(channel, 'Automatic')
  await user.click(
    await screen.findByRole('option', { name: 'Automatic routing' })
  )
  expect(model).toHaveValue('')
  await user.type(model, 'replacement')
  await user.click(
    await screen.findByRole('option', { name: 'replacement-image' })
  )
  await user.click(submit)
  expect(accepted).toHaveBeenCalledWith('asyncimg_retested')
  expect(retestMediaTask).toHaveBeenCalledWith(
    task.id,
    alternateKey.id,
    expect.any(String),
    {
      channel_id: 0,
      model: 'replacement-image',
    }
  )
})

function mount(content: React.ReactNode) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  clients.push(client)
  return render(
    <QueryClientProvider client={client}>{content}</QueryClientProvider>
  )
}
function setMobileViewport() {
  const matchMedia = window.matchMedia.bind(window)
  vi.spyOn(window, 'matchMedia').mockImplementation((query) => ({
    ...matchMedia(query),
    matches: query === '(max-width: 640px)' || matchMedia(query).matches,
  }))
}
beforeEach(() => {
  // jsdom has no Web Animations API; native preview geometry is checked in the browser.
  Object.defineProperty(HTMLElement.prototype, 'getAnimations', {
    configurable: true,
    value: () => [],
  })
  useAuthStore
    .getState()
    .auth.setUser({ id: 101, username: 'creator', role: 100 })
  vi.mocked(getImageTasks).mockResolvedValue({
    items: [task],
    total: 1,
    pages: 1,
    stats: {
      queued: 30,
      processing: 5,
      succeeded: 96,
      failed: 4,
      image_count: 500,
      average_duration_ms: 54000,
    },
  })
  vi.mocked(getImageTask).mockResolvedValue(detail)
  vi.mocked(getMediaTaskPlatforms).mockResolvedValue([
    'azure',
    'gemini',
    'kling',
    'openai',
  ])
  vi.mocked(imageRequest).mockResolvedValue({
    url: 'https://example.com/result.png',
  })
})
afterEach(() => {
  toast.dismiss()
  for (const client of clients) client.clear()
  clients.length = 0
  useAuthStore.getState().auth.reset()
})

test('shows the upscale type and dimensions and filters by the upscale operation', async () => {
  vi.mocked(getImageTasks).mockResolvedValue({
    items: [
      {
        ...task,
        request_type: 'upscale',
        requested_resolution: undefined,
        requested_size: '3×',
        actual_size: '3000x2400',
        aspect_ratio: '',
      },
    ],
    total: 1,
    pages: 1,
    stats: {},
  })
  const user = userEvent.setup()
  mount(<ImageTaskCenter admin={false} />)

  expect(await screen.findByText('Image upscale')).toBeVisible()
  expect(screen.getByText('3× · 3000x2400')).toBeVisible()
  await user.click(screen.getByRole('button', { name: 'More filters' }))
  await user.click(screen.getByRole('combobox', { name: 'Request type' }))
  await user.click(screen.getByRole('option', { name: 'Image upscale' }))
  await user.click(screen.getByRole('button', { name: 'Apply filters' }))
  await waitFor(() =>
    expect(
      vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('request_type')
    ).toBe('upscale')
  )
})

test.each([
  { admin: false, label: 'PNG layers', mode: 'layers' },
  { admin: true, label: 'SVG layers', mode: 'svg_layers' },
])(
  'applies the $label media filter (admin=$admin)',
  async ({ admin, label, mode }) => {
    const user = userEvent.setup()
    mount(<ImageTaskCenter admin={admin} />)

    await user.click(screen.getByRole('button', { name: 'More filters' }))
    await user.click(screen.getByRole('combobox', { name: 'Media type' }))
    await user.click(screen.getByRole('option', { name: label }))
    await user.click(screen.getByRole('button', { name: 'Apply filters' }))

    await waitFor(() => {
      const request = vi.mocked(getImageTasks).mock.calls.at(-1)
      expect(request?.[0]).toBe(admin)
      expect(request?.[1].get('media_type')).toBe(mode)
    })
  }
)

test.each([
  {
    admin: false,
    mobile: false,
    platform: 'openai',
    provider: undefined,
    requestType: 'text_to_image',
    label: 'Text to image',
    platformLabel: 'OpenAI',
  },
  {
    admin: true,
    mobile: false,
    platform: 'openai',
    provider: undefined,
    requestType: 'text_to_image',
    label: 'Text to image',
    platformLabel: 'OpenAI',
  },
  {
    admin: false,
    mobile: true,
    platform: 'gemini',
    provider: undefined,
    requestType: 'image_to_image',
    label: 'Image to image',
    platformLabel: 'Gemini',
  },
  {
    admin: true,
    mobile: true,
    platform: 'gemini',
    provider: undefined,
    requestType: 'image_to_image',
    label: 'Image to image',
    platformLabel: 'Gemini',
  },
  {
    admin: false,
    mobile: false,
    platform: 'mixed',
    provider: 'private-video-plugin',
    requestType: 'reference_to_video',
    label: 'References to video',
    platformLabel: 'private-video-plugin',
  },
  {
    admin: true,
    mobile: false,
    platform: 'mixed',
    provider: 'private-video-plugin',
    requestType: 'reference_to_video',
    label: 'References to video',
    platformLabel: 'private-video-plugin',
  },
  {
    admin: false,
    mobile: true,
    platform: 'mixed',
    provider: undefined,
    requestType: 'text_to_video',
    label: 'Text to video',
    platformLabel: 'Mixed scheduling',
  },
  {
    admin: true,
    mobile: true,
    platform: 'mixed',
    provider: undefined,
    requestType: 'text_to_video',
    label: 'Text to video',
    platformLabel: 'Mixed scheduling',
  },
  {
    admin: false,
    mobile: false,
    platform: undefined,
    provider: undefined,
    requestType: 'image_to_image',
    label: 'Image to image',
    platformLabel: undefined,
  },
] as const)(
  'platform visibility follows admin=$admin in the $requestType list and details (mobile=$mobile, provider=$provider)',
  async ({
    admin,
    mobile,
    platform,
    provider,
    requestType,
    label,
    platformLabel,
  }) => {
    if (mobile) setMobileViewport()
    const displayedTask: ImageTask = {
      ...task,
      platform,
      provider,
      media_type: requestType.endsWith('_video') ? 'video' : 'image',
      request_type: requestType,
    }
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [displayedTask],
      total: 1,
      pages: 1,
      stats: {},
    })
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      task: displayedTask,
      results: [],
    })
    const user = userEvent.setup()
    mount(<ImageTaskCenter admin={admin} />)
    const openDetails = await screen.findByRole('button', { name: task.id })
    const listTask = mobile
      ? screen.getByRole('article', { name: task.id })
      : screen.getByRole('row', { name: new RegExp(task.id) })
    expect(within(listTask).getByText(label)).toBeVisible()
    if (admin && platformLabel) {
      expect(within(listTask).getByText(platformLabel)).toBeVisible()
    } else {
      for (const name of [
        'OpenAI',
        'Gemini',
        'Mixed scheduling',
        'private-video-plugin',
      ]) {
        expect(within(listTask).queryByText(name)).not.toBeInTheDocument()
        expect(within(listTask).queryByTitle(name)).not.toBeInTheDocument()
        expect(within(listTask).queryByLabelText(name)).not.toBeInTheDocument()
      }
    }
    if (!mobile) {
      expect(
        screen.getByRole('columnheader', {
          name: admin ? 'Platform' : 'Request type',
        })
      ).toBeVisible()
    }
    await user.click(openDetails)
    const dialog = await screen.findByRole('dialog', {
      name: 'Media task details',
    })
    expect(await within(dialog).findByText(label)).toBeVisible()
    if (admin && platformLabel) {
      expect(within(dialog).getByText(platformLabel)).toBeVisible()
    } else {
      for (const name of [
        'OpenAI',
        'Gemini',
        'Mixed scheduling',
        'private-video-plugin',
      ]) {
        expect(within(dialog).queryByText(name)).not.toBeInTheDocument()
        expect(within(dialog).queryByTitle(name)).not.toBeInTheDocument()
        expect(within(dialog).queryByLabelText(name)).not.toBeInTheDocument()
      }
    }
  }
)

test.each([false, true])(
  'user task filters omit platforms and refresh only tasks (mobile=%s)',
  async (mobile) => {
    if (mobile) setMobileViewport()
    const user = userEvent.setup()
    mount(<ImageTaskCenter />)
    await screen.findByRole('button', { name: task.id })
    expect(
      screen.queryByRole('combobox', { name: 'Platform' })
    ).not.toBeInTheDocument()
    expect(getMediaTaskPlatforms).not.toHaveBeenCalled()
    const searchField = screen
      .getByLabelText('Search tasks')
      .closest('div')?.parentElement
    expect(searchField).toHaveClass('xl:col-span-7')
    const statusField = screen
      .getByRole('combobox', { name: 'Status' })
      .closest('div')?.parentElement
    expect(statusField).toHaveClass('col-span-2')
    await user.click(screen.getByRole('button', { name: /^More filters/ }))
    expect(
      screen.queryByRole('combobox', { name: 'Platform' })
    ).not.toBeInTheDocument()
    if (mobile) await user.click(screen.getByRole('button', { name: 'Close' }))
    const refresh = screen.getByRole('button', { name: 'Refresh' })
    await waitFor(() => expect(refresh).toBeEnabled())
    await user.click(refresh)
    await waitFor(() => expect(getImageTasks).toHaveBeenCalledTimes(2))
    expect(getMediaTaskPlatforms).not.toHaveBeenCalled()
  }
)

test.each([
  { mobile: false, finishedAt: 0, expected: '—' },
  { mobile: true, finishedAt: 0, expected: '—' },
  { mobile: false, finishedAt: task.created_at, expected: '0.0s' },
  { mobile: true, finishedAt: task.created_at, expected: '0.0s' },
])(
  'shows $expected for a refunded video with finished_at=$finishedAt (mobile=$mobile)',
  async ({ mobile, finishedAt, expected }) => {
    if (mobile) setMobileViewport()
    const failedTask: ImageTask = {
      ...task,
      media_type: 'video',
      status: 'failed',
      billing_status: 'refunded',
      finished_at: finishedAt,
    }
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [failedTask],
      total: 1,
      pages: 1,
      stats: {},
    })
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      task: failedTask,
      results: [],
    })

    const user = userEvent.setup()
    mount(<ImageTaskCenter />)
    const openDetails = await screen.findByRole('button', { name: task.id })
    const listTask = mobile
      ? screen.getByRole('article', { name: task.id })
      : screen.getByRole('row', { name: new RegExp(task.id) })
    expect(
      within(listTask).getByText('Time spent').nextElementSibling
    ).toHaveTextContent(expected)

    await user.click(openDetails)
    const dialog = await screen.findByRole('dialog')
    expect(
      (await within(dialog).findByText('Time spent')).nextElementSibling
    ).toHaveTextContent(expected)
  }
)

test.each(['storage_failed', 'billing_failed'])(
  'counts elapsed time for %s while an automatic retry is scheduled',
  (status) => {
    expect(
      formatImageTaskElapsedTime(
        { ...task, status, next_attempt_at: task.created_at + 30 },
        task.created_at + 20
      )
    ).toBe('20.0s')
  }
)

test.each([
  { mediaType: 'image', mobile: false },
  { mediaType: 'image', mobile: true },
  { mediaType: 'video', mobile: false },
  { mediaType: 'video', mobile: true },
] as const)(
  'administrator $mediaType details show and copy the full upstream task ID (mobile=$mobile)',
  async ({ mediaType, mobile }) => {
    if (mobile) setMobileViewport()
    const upstreamTaskId = `provider-task-${'a'.repeat(220)}`
    const user = userEvent.setup()
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      results: [],
      task: {
        ...task,
        media_type: mediaType,
        upstream_task_id: upstreamTaskId,
      },
    })
    mount(
      <ImageTaskDetails
        id={task.id}
        admin
        userId={101}
        canManage={false}
        onClose={vi.fn()}
        onManage={vi.fn()}
      />
    )
    const label = await screen.findByText('Upstream Task ID')
    const field = label.parentElement
    assert(field)
    expect(within(field).getByText(upstreamTaskId)).toHaveClass('break-all')
    expect(screen.getByText(task.id)).toBeVisible()
    await user.click(
      within(field).getByRole('button', { name: 'Copy Task ID' })
    )
    expect(await navigator.clipboard.readText()).toBe(upstreamTaskId)
  }
)

test.each([
  { admin: false, upstreamTaskId: 'private-provider-task' },
  { admin: true, upstreamTaskId: undefined },
  { admin: true, upstreamTaskId: '' },
])(
  'task details omit the upstream ID when unauthorized or unavailable (admin=$admin, id=$upstreamTaskId)',
  async ({ admin, upstreamTaskId }) => {
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      results: [],
      task: { ...task, upstream_task_id: upstreamTaskId },
    })
    mount(
      <ImageTaskDetails
        id={task.id}
        admin={admin}
        userId={101}
        canManage={false}
        onClose={vi.fn()}
        onManage={vi.fn()}
      />
    )
    await screen.findByText(task.id)
    expect(screen.queryByText('Upstream Task ID')).not.toBeInTheDocument()
    expect(screen.queryByText('private-provider-task')).not.toBeInTheDocument()
  }
)

test.each([false, true])(
  'a conditional video task with private platform fields omitted still renders its public model (mobile=%s)',
  async (mobile) => {
    if (mobile) setMobileViewport()
    const publicTask: ImageTask = {
      ...task,
      media_type: 'video',
      model: 'seedance2.5-A',
      platform: undefined,
      provider: undefined,
    }
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [publicTask],
      total: 1,
      pages: 1,
      stats: {},
    })
    mount(<ImageTaskCenter />)
    await screen.findByRole('button', { name: task.id })
    const listTask = mobile
      ? screen.getByRole('article', { name: task.id })
      : screen.getByRole('row', { name: new RegExp(task.id) })
    expect(within(listTask).getByText('seedance2.5-A')).toBeVisible()
    expect(within(listTask).queryByText('OpenAI')).not.toBeInTheDocument()
  }
)

test.each([
  { admin: false, mobile: false, status: 'queued', upstreamProgress: 0 },
  { admin: true, mobile: false, status: 'processing', upstreamProgress: 42.5 },
  { admin: false, mobile: true, status: 'queued', upstreamProgress: 0 },
  { admin: true, mobile: true, status: 'processing', upstreamProgress: 42.5 },
  { admin: false, mobile: false, status: 'succeeded', upstreamProgress: 100 },
  { admin: true, mobile: true, status: 'failed', upstreamProgress: 42.5 },
])(
  'admin=$admin mobile=$mobile shows independent upstream progress for $status in the list and details',
  async ({ admin, mobile, status, upstreamProgress }) => {
    if (mobile) setMobileViewport()
    const upstreamTask = {
      ...task,
      media_type: 'video',
      provider: 'drama',
      status,
      upstream_progress: upstreamProgress,
    } satisfies ImageTask
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [upstreamTask],
      total: 1,
      pages: 1,
      stats: {},
    })
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      task: upstreamTask,
      results: [],
    })
    const user = userEvent.setup()
    mount(<ImageTaskCenter admin={admin} />)
    const openDetails = await screen.findByRole('button', { name: task.id })
    const listTask = mobile
      ? screen.getByRole('article', { name: task.id })
      : screen.getByRole('row', { name: new RegExp(task.id) })
    const upstreamLabel = `Upstream progress ${upstreamProgress}%`
    expect(within(listTask).getByText(upstreamLabel)).toBeVisible()
    if (status === 'queued') {
      expect(within(listTask).getByText('Queued')).toBeVisible()
      expect(within(listTask).queryByText('Processing')).not.toBeInTheDocument()
    }
    if (imageTaskProgress(upstreamTask) !== null) {
      expect(within(listTask).getByText(/20%/)).toBeVisible()
    }
    await user.click(openDetails)
    const dialog = await screen.findByRole('dialog')
    expect(await within(dialog).findByText(upstreamLabel)).toBeVisible()
  }
)

test.each([
  { mobile: false, upstreamProgress: undefined },
  { mobile: true, upstreamProgress: 101 },
])(
  'mobile=$mobile hides missing or invalid upstream progress in the list and details',
  async ({ mobile, upstreamProgress }) => {
    if (mobile) setMobileViewport()
    const upstreamTask = { ...task, upstream_progress: upstreamProgress }
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [upstreamTask],
      total: 1,
      pages: 1,
      stats: {},
    })
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      task: upstreamTask,
      results: [],
    })
    const user = userEvent.setup()
    mount(<ImageTaskCenter />)
    const openDetails = await screen.findByRole('button', { name: task.id })
    expect(screen.queryByText(/Upstream progress/)).not.toBeInTheDocument()
    await user.click(openDetails)
    const dialog = await screen.findByRole('dialog')
    expect(
      within(dialog).queryByText(/Upstream progress/)
    ).not.toBeInTheDocument()
  }
)

test.each([
  { upstreamProgress: undefined, expected: null },
  { upstreamProgress: Number.NaN, expected: null },
  { upstreamProgress: Infinity, expected: null },
  { upstreamProgress: -1, expected: null },
  { upstreamProgress: 101, expected: null },
  { upstreamProgress: 0, expected: 0 },
  { upstreamProgress: 42.5, expected: 42.5 },
  { upstreamProgress: 100, expected: 100 },
])(
  'upstream progress $upstreamProgress preserves valid percentages and hides invalid values',
  ({ upstreamProgress, expected }) => {
    expect(
      imageTaskUpstreamProgress({
        ...task,
        upstream_progress: upstreamProgress,
      })
    ).toBe(expected)
  }
)

test.each([
  { message: '', expected: 'Failed to load image' },
  { message: 'Image link expired', expected: 'Image link expired' },
])(
  'an image download failure displays "$expected"',
  async ({ message, expected }) => {
    const user = userEvent.setup()
    const url = '/api/image-objects/imo_example/content?signature=example'
    vi.mocked(imageBlob).mockRejectedValueOnce(new Error(message))
    render(
      <>
        <Toaster />
        <ImageResults images={[{ id: 'image', url }]} />
      </>
    )

    await user.click(screen.getByRole('button', { name: 'Download image' }))

    expect(await screen.findByText(expected)).toBeVisible()
  }
)

test.each([false, true])(
  'image task details preview the result file URL directly (admin=%s)',
  async (admin) => {
    const link = '/v1/media/files/img_0123456789abcdef0123456789abcdef.png'
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      results: [{ ...detail.results[0], url: link }],
    })
    mount(
      <ImageTaskDetails
        id={task.id}
        admin={admin}
        userId={101}
        canManage={admin}
        onClose={vi.fn()}
        onManage={vi.fn()}
      />
    )

    expect(await screen.findByAltText('Generated image')).toHaveAttribute(
      'src',
      link
    )
    expect(imageRequest).not.toHaveBeenCalled()
    expect(imageBlob).not.toHaveBeenCalled()
  }
)

test('replacing a protected image releases the previous preview URL', async () => {
  const first = new Blob(['first'], { type: 'image/png' })
  const second = new Blob(['second'], { type: 'image/png' })
  const revokeObjectURL = vi.fn()
  vi.stubGlobal(
    'URL',
    class extends URL {
      static createObjectURL = vi
        .fn()
        .mockReturnValueOnce('blob:first')
        .mockReturnValueOnce('blob:second')
      static revokeObjectURL = revokeObjectURL
    }
  )
  try {
    const view = render(
      <ImageResults
        images={[{ id: 'private', url: '/private', blob: first }]}
      />
    )
    await waitFor(() =>
      expect(screen.getByAltText('Generated image')).toHaveAttribute(
        'src',
        'blob:first'
      )
    )
    view.rerender(
      <ImageResults
        images={[{ id: 'private', url: '/private', blob: second }]}
      />
    )
    await waitFor(() =>
      expect(screen.getByAltText('Generated image')).toHaveAttribute(
        'src',
        'blob:second'
      )
    )
    expect(revokeObjectURL).toHaveBeenCalledWith('blob:first')
    view.unmount()
    expect(revokeObjectURL).toHaveBeenCalledWith('blob:second')
  } finally {
    vi.unstubAllGlobals()
  }
})

test.each([
  { admin: false, mobile: false },
  { admin: false, mobile: true },
  { admin: true, mobile: false },
  { admin: true, mobile: true },
])(
  'successful task cost uses all filtered results after average duration (admin=$admin, mobile=$mobile)',
  async ({ admin, mobile }) => {
    if (mobile) setMobileViewport()
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [
        {
          ...task,
          status: 'succeeded',
          billing_status: 'succeeded',
          cost: 0.12,
        },
      ],
      total: 100,
      pages: 5,
      stats: { succeeded: 96, succeeded_cost: 12.3456789 },
    })
    mount(<ImageTaskCenter admin={admin} />)
    await screen.findByRole('button', { name: task.id })
    expect(vi.mocked(getImageTasks).mock.calls[0]?.[0]).toBe(admin)
    const statistics = screen.getByLabelText('Task statistics')
    const costLabel = within(statistics).getByText('Successful task cost')
    expect(costLabel.nextElementSibling?.textContent).toBe('$12.345679')
    expect(
      within(statistics)
        .getAllByRole('term')
        .slice(-2)
        .map((term) => term.textContent)
    ).toEqual(['Average duration', 'Successful task cost'])
    if (mobile) {
      expect(costLabel.parentElement).toHaveClass('col-span-6')
      expect(
        within(statistics).getByText('Average duration').parentElement
      ).toHaveClass('col-span-3')
    }
  }
)

test.each([false, true])(
  'successful task cost follows applied filters and reset without using draft filters (admin=%s)',
  async (admin) => {
    vi.mocked(getImageTasks).mockImplementation(async (_admin, params) => ({
      items: [task],
      total: 1,
      pages: 1,
      stats: { succeeded_cost: params.get('q') === 'flare' ? 0.25 : 0.75 },
    }))
    mount(<ImageTaskCenter admin={admin} />)
    const statistics = screen.getByLabelText('Task statistics')
    expect(await within(statistics).findByText('$0.75')).toBeVisible()
    const user = userEvent.setup()
    await user.type(screen.getByLabelText('Search tasks'), 'flare')
    expect(within(statistics).getByText('$0.75')).toBeVisible()
    await user.click(screen.getByRole('button', { name: 'Apply filters' }))
    expect(await within(statistics).findByText('$0.25')).toBeVisible()
    await user.click(screen.getByRole('button', { name: 'Reset' }))
    expect(await within(statistics).findByText('$0.75')).toBeVisible()
    expect(screen.getByLabelText('Search tasks')).toHaveValue('')
  }
)

test.each(
  [false, true].flatMap((admin) =>
    [
      { name: 'empty results', succeededCost: 0, expected: '$0' },
      { name: 'missing total', succeededCost: undefined, expected: '—' },
      { name: 'unavailable total', succeededCost: null, expected: '—' },
    ].map((scenario) => ({ ...scenario, admin }))
  )
)(
  'successful task cost displays $expected for $name (admin=$admin)',
  async ({ admin, succeededCost, expected }) => {
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [],
      total: 0,
      pages: 0,
      stats:
        succeededCost === undefined ? {} : { succeeded_cost: succeededCost },
    })
    mount(<ImageTaskCenter admin={admin} />)
    await screen.findByText('No image tasks found')
    expect(
      within(screen.getByLabelText('Task statistics')).getByText(
        'Successful task cost'
      ).nextElementSibling?.textContent
    ).toBe(expected)
  }
)

test('user successful task cost updates from the user response on refresh', async () => {
  vi.mocked(getImageTasks).mockResolvedValue({
    items: [task],
    total: 1,
    pages: 1,
    stats: { succeeded_cost: 12.34 },
  })
  mount(<ImageTaskCenter />)
  await screen.findByRole('button', { name: task.id })
  const statistics = screen.getByLabelText('Task statistics')
  expect(within(statistics).getByText('$12.34')).toBeVisible()
  expect(vi.mocked(getImageTasks).mock.calls[0]?.[0]).toBe(false)
  vi.mocked(getImageTasks).mockResolvedValue({
    items: [task],
    total: 1,
    pages: 1,
    stats: { succeeded_cost: 13.5 },
  })
  const user = userEvent.setup()
  await user.click(screen.getByRole('button', { name: 'Refresh' }))
  expect(await within(statistics).findByText('$13.5')).toBeVisible()
  expect(vi.mocked(getImageTasks).mock.lastCall?.[0]).toBe(false)
})

test.each([
  { mobile: false, status: 'failed' },
  { mobile: true, status: 'failed' },
  { mobile: false, status: 'execution_unknown' },
  { mobile: true, status: 'execution_unknown' },
])(
  '$status keeps its status in the list and shows failure information only in details (mobile=$mobile)',
  async ({ mobile, status }) => {
    if (mobile) setMobileViewport()
    const failedTask = {
      ...task,
      status,
      billing_status: status === 'failed' ? 'refunded' : 'pending',
      error_code: 'upstream_failed',
      error_message:
        status === 'failed'
          ? 'Reference image exceeds the upstream 20MB limit.'
          : 'Upstream transport failed after dispatch',
      failure_code: 610,
      error_summary:
        status === 'failed'
          ? 'Upstream rejected the request; the exact cause is not confirmed'
          : 'Upstream execution could not be confirmed',
      error_suggestion:
        'Do not submit again until an administrator has checked the upstream result and billing.',
      error_retryable: false,
      error_stage: 'submit',
    } satisfies ImageTask
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [failedTask],
      total: 1,
      pages: 1,
      stats: {},
    })
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      task: failedTask,
      results: [],
    })
    mount(<ImageTaskCenter admin />)
    const openDetails = await screen.findByRole('button', { name: task.id })
    const listTask = mobile
      ? screen.getByRole('article', { name: task.id })
      : screen.getByRole('row', { name: new RegExp(task.id) })
    expect(
      within(listTask).getByText(
        status === 'failed' ? 'Failed' : 'Execution unknown'
      )
    ).toBeVisible()
    expect(
      screen.getAllByText(status === 'failed' ? 'Refunded' : 'Pending').length
    ).toBeGreaterThan(0)
    for (const message of [
      failedTask.error_summary,
      failedTask.error_message,
      failedTask.error_suggestion,
      'Task stage',
    ]) {
      expect(screen.queryByText(message)).not.toBeInTheDocument()
    }
    expect(screen.queryByText(/20%/)).not.toBeInTheDocument()
    expect(screen.queryByRole('progressbar')).not.toBeInTheDocument()
    const user = userEvent.setup()
    await user.click(openDetails)
    const dialog = await screen.findByRole('dialog')
    expect(
      await within(dialog).findByText(failedTask.error_summary)
    ).toBeVisible()
    expect(within(dialog).getByText(failedTask.error_suggestion)).toBeVisible()
    expect(within(dialog).getByText('Upstream submission')).toBeVisible()
    expect(within(dialog).getByText('Failure reason')).toBeVisible()
    expect(within(dialog).getByText(failedTask.error_message)).toBeVisible()
  }
)

test.each([
  {
    action: 'retry_submission',
    rule: 'upstream_failed',
    retryable: true,
    visible: true,
  },
  {
    action: 'poll_same_job',
    rule: 'upstream_failed',
    retryable: true,
    visible: true,
  },
  {
    action: 'poll_same_job',
    rule: 'upstream_pending',
    retryable: true,
    visible: false,
  },
  {
    action: 'switch_account',
    rule: 'upstream_image_reference_incompatible',
    reason: 'incompatible_image_reference',
    retryable: true,
    visible: true,
  },
  {
    action: 'switch_account',
    rule: 'upstream_image_submission_rejected',
    reason: 'submission_rejected_without_diagnostic',
    retryable: true,
    visible: true,
  },
  {
    action: 'manual_recovery',
    rule: 'quota_cache_reservation_unknown',
    retryable: false,
    visible: true,
  },
])(
  '$action/$rule keeps recovery status in the list and recovery information in details',
  async ({
    action,
    rule,
    reason = 'temporary_failure',
    retryable,
    visible,
  }) => {
    const message = 'Previous upstream diagnostic'
    const retryTask: ImageTask = {
      ...task,
      status: 'queued',
      error_code: 'upstream_failed',
      error_message: message,
      error_retryable: retryable,
      next_attempt_at: 1789600040,
      retry_decision: {
        version: 1,
        stage: 'poll',
        action,
        reason,
        rule,
        used: 1,
        limit: 2,
        total_used: 1,
        total_limit: 4,
        recorded_at: 1789600009,
      },
    }
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [retryTask],
      total: 1,
      pages: 1,
      stats: {},
    })
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      task: retryTask,
      results: [],
    })
    mount(<ImageTaskCenter />)
    const openDetails = await screen.findByRole('button', { name: task.id })
    expect(screen.queryByText(message)).not.toBeInTheDocument()
    expect(screen.queryByText('Next retry')).not.toBeInTheDocument()
    expect(screen.queryByText('Total retries')).not.toBeInTheDocument()
    if (visible && retryable) {
      expect(screen.getByText(/Retry scheduled/)).toBeVisible()
    } else {
      expect(screen.queryByText(/Retry scheduled/)).not.toBeInTheDocument()
    }
    const user = userEvent.setup()
    await user.click(openDetails)
    const dialog = await screen.findByRole('dialog')
    if (!visible) {
      await within(dialog).findByRole('heading', { name: 'Retry decision' })
      expect(within(dialog).queryByRole('status')).not.toBeInTheDocument()
      return
    }
    const notice = await within(dialog).findByRole('status')
    expect(within(notice).getByText(message)).toBeVisible()
    if (!retryable) {
      expect(within(notice).queryByText('Next retry')).not.toBeInTheDocument()
      return
    }
    expect(within(notice).getByText('Next retry')).toBeVisible()
    expect(within(notice).getByText('Total retries')).toBeVisible()
    if (reason === 'incompatible_image_reference') {
      expect(
        within(dialog).getByText(
          i18next.t('The selected image route is incompatible')
        )
      ).toBeVisible()
      expect(within(dialog).queryByText(reason)).not.toBeInTheDocument()
    }
    if (reason === 'submission_rejected_without_diagnostic') {
      expect(
        within(dialog).getByText(i18next.t('Temporary failure is retryable'))
      ).toBeVisible()
      expect(within(dialog).queryByText(reason)).not.toBeInTheDocument()
    }
    if (action === 'poll_same_job') {
      expect(
        within(notice).getByText(
          'The existing upstream job will be checked again; no new generation will be submitted.'
        )
      ).toBeVisible()
      expect(
        within(notice).queryByText(
          'The task is scheduled for another submission within its retry limits.'
        )
      ).not.toBeInTheDocument()
    }
  }
)

test.each([
  'failed',
  'expired',
  'execution_unknown',
  'storage_failed',
  'billing_failed',
  'succeeded',
])(
  '%s never shows a stale generation percentage or hides a final issue behind an old healthy poll',
  (status) => {
    const finalTask: ImageTask = {
      ...task,
      status,
      error_code: 'old_diagnostic',
      error_message: 'Stored diagnostic',
      retry_decision: {
        version: 1,
        stage: 'poll',
        action: 'poll_same_job',
        reason: 'accepted_job',
        rule: 'upstream_pending',
        used: 0,
        limit: 0,
        total_used: 0,
        total_limit: 4,
        recorded_at: 1,
      },
    }
    expect(imageTaskProgress(finalTask)).toBeNull()
    if (status === 'succeeded') expect(imageTaskIssue(finalTask)).toBeNull()
    else expect(imageTaskIssue(finalTask)).not.toBeNull()
  }
)

test.each([
  { status: 'succeeded', result_expired: true, expires_at: 0, expected: true },
  {
    status: 'succeeded',
    storage_status: 'expired',
    result_expired: false,
    expires_at: 0,
    expected: true,
  },
  { status: 'succeeded', expires_at: 1, expected: true },
  { status: 'succeeded', expires_at: 0, expected: false },
  { status: 'succeeded', expires_at: 4_000_000_000, expected: false },
  {
    status: 'succeeded',
    result_expired: false,
    expires_at: 1,
    expected: true,
  },
  { status: 'failed', result_expired: true, expires_at: 1, expected: false },
  {
    status: 'expired',
    billing_status: 'settled',
    expires_at: 1,
    expected: false,
  },
])(
  'file expiry is separate from task outcome for $status with expiry $expires_at and flag $result_expired',
  ({ expected, ...fields }) => {
    expect(imageTaskResultExpired({ ...task, ...fields })).toBe(expected)
  }
)

test('public details show the translated explanation and concrete failure reason immediately', async () => {
  vi.mocked(getImageTask).mockResolvedValue({
    ...detail,
    results: [],
    task: {
      ...task,
      status: 'failed',
      billing_status: 'refunded',
      error_code: 'upstream_failed',
      failure_code: 610,
      error_summary:
        'Upstream rejected the request; the exact cause is not confirmed',
      error_suggestion:
        'Ask the service provider to check the request format, model compatibility, and upstream request ID.',
      error_message: 'Request contains an invalid argument.',
      error_stage: 'submit',
      error_retryable: false,
    },
  })
  mount(
    <ImageTaskDetails
      id={task.id}
      admin={false}
      userId={101}
      canManage={false}
      onClose={vi.fn()}
      onManage={vi.fn()}
    />
  )
  expect(
    await screen.findByText(
      'Upstream rejected the request; the exact cause is not confirmed'
    )
  ).toBeVisible()
  expect(screen.getByText('Upstream submission')).toBeVisible()
  expect(screen.getByText('Failure reason')).toBeVisible()
  expect(
    screen.getByText('Request contains an invalid argument.')
  ).toBeVisible()
  expect(
    screen.queryByRole('button', { name: /Attempt history/ })
  ).not.toBeInTheDocument()
})

test.each([
  { diagnostics: false, original: '' },
  { diagnostics: true, original: '' },
  {
    diagnostics: false,
    original:
      'The request failed because the output video may contain sensitive information.',
  },
  {
    diagnostics: true,
    original:
      'The request failed because the output video may contain sensitive information.',
  },
])(
  'structured video failure explains the original once without repeating the API message (diagnostics=$diagnostics, original=$original)',
  ({ diagnostics, original }) => {
    const summary =
      '上游审核认为生成的视频可能包含敏感内容，已拦截输出；未提供具体敏感类别或画面位置。'
    const suggestion =
      '请检查提示词和参考素材是否符合上游内容规则，调整后再提交。'
    const failedTask = {
      ...task,
      media_type: 'video' as const,
      status: 'failed',
      billing_status: 'refunded',
      error_summary: summary,
      error_suggestion: suggestion,
      error_detail: original,
      error_message: `${summary}\n处理建议：${suggestion}${original ? `\n原始错误：${original}` : ''}`,
    }
    render(<ImageTaskNotice task={failedTask} diagnostics={diagnostics} />)
    const notice = screen.getByRole('status')
    expect(within(notice).getByText(summary)).toBeVisible()
    expect(within(notice).getByText(suggestion)).toBeVisible()
    expect(notice.textContent?.split(summary)).toHaveLength(2)
    expect(notice.textContent?.split(suggestion)).toHaveLength(2)
    expect(
      within(notice).queryByText(failedTask.error_message)
    ).not.toBeInTheDocument()
    if (original) {
      expect(within(notice).getByText(original)).toBeVisible()
    } else {
      expect(
        within(notice).queryByText('Failure reason')
      ).not.toBeInTheDocument()
    }
  }
)

test.each([
  { media_type: 'video', error_detail: undefined },
  { media_type: 'image', error_detail: 'Unrelated structured diagnostic' },
] as const)(
  '$media_type failure preserves the existing diagnostic when structured video detail is unavailable',
  ({ media_type, error_detail }) => {
    const failedTask = {
      ...task,
      media_type,
      status: 'failed',
      error_summary: 'Recorded explanation',
      error_message:
        'The original failure from the existing API remains visible.',
      error_detail,
    }
    render(<ImageTaskNotice task={failedTask} diagnostics />)
    expect(screen.getByText(failedTask.error_message)).toBeVisible()
    if (error_detail) {
      expect(screen.queryByText(error_detail)).not.toBeInTheDocument()
    }
  }
)

test.each<{
  summary: string
  key: string
  params: Record<string, string | number>
  translated: string
}>([
  {
    summary: 'Reference image exceeds the upstream limit of 50MB',
    key: 'Reference image exceeds the upstream limit of {{limit}}',
    params: { limit: '50MB' },
    translated: '参考图超过上游 50MB 限制',
  },
  {
    summary:
      'The generation attempt timed out after 300 seconds, and no alternative account is available',
    key: 'The generation attempt timed out after {{seconds}} seconds, and no alternative account is available',
    params: { seconds: 300 },
    translated: '本次生图尝试耗时 300 秒后超时，且没有备用账号可切换',
  },
])(
  'concrete failure details translate recorded values: $summary',
  async ({ summary, key, params, translated }) => {
    const failedTask = {
      ...task,
      status: 'failed',
      error_summary: summary,
      error_summary_key: key,
      error_summary_params: params,
      error_message: 'Sanitized original upstream diagnostic',
    }
    i18next.addResourceBundle('zh', 'translation', zh.translation)
    try {
      render(<ImageTaskNotice task={failedTask} diagnostics />)
      expect(screen.getByText(summary)).toBeVisible()
      await act(async () => {
        await i18next.changeLanguage('zh')
      })
      expect(screen.getByText(translated)).toBeVisible()
      expect(
        screen.queryByText(/\{\{(?:limit|seconds)\}\}/)
      ).not.toBeInTheDocument()
      expect(screen.getByText(failedTask.error_message)).toBeVisible()
    } finally {
      await act(async () => {
        await i18next.changeLanguage('en')
      })
      i18next.removeResourceBundle('zh', 'translation')
    }
  }
)

test('structured image route incompatibility translates the explanation and shows the original once', async () => {
  const summary =
    'The selected upstream route does not support the requested image size or resolution'
  const suggestion =
    'This task stopped after the upstream rejection; no account switch is scheduled. Ask the administrator to enable a compatible route before submitting again.'
  const summaryZh = '当前上游线路不支持本次请求的图片尺寸或分辨率档位。'
  const suggestionZh =
    '本任务在上游拒绝后已停止，没有安排自动换号。请管理员检查支持该尺寸或分辨率的线路及账号，确认可用后再提交。'
  const original =
    'No eligible upstream image provider supports the requested image size or resolution tier. Adjust size/resolution or select a compatible route.'
  const failedTask = {
    ...task,
    media_type: 'image' as const,
    status: 'failed',
    error_summary: summaryZh,
    error_summary_key: summary,
    error_suggestion: suggestionZh,
    error_suggestion_key: suggestion,
    error_detail: original,
    error_message: `${summaryZh}\n处理建议：${suggestionZh}\n原始错误：${original}`,
    error_retryable: false,
  }
  i18next.addResourceBundle('zh', 'translation', zh.translation)
  try {
    render(<ImageTaskNotice task={failedTask} diagnostics />)
    const notice = screen.getByRole('status')
    expect(within(notice).getByText(summary)).toBeVisible()
    expect(within(notice).getByText(suggestion)).toBeVisible()
    expect(within(notice).getByText(original)).toBeVisible()
    expect(notice.textContent?.split(original)).toHaveLength(2)
    expect(
      within(notice).queryByText(failedTask.error_message)
    ).not.toBeInTheDocument()
    await act(async () => {
      await i18next.changeLanguage('zh')
    })
    expect(within(notice).getByText(summaryZh)).toBeVisible()
    expect(within(notice).getByText(suggestionZh)).toBeVisible()
    expect(notice.textContent?.split(summaryZh)).toHaveLength(2)
    expect(notice.textContent?.split(suggestionZh)).toHaveLength(2)
    expect(notice.textContent?.split(original)).toHaveLength(2)
    expect(within(notice).queryByText('Next retry')).not.toBeInTheDocument()
  } finally {
    await act(async () => {
      await i18next.changeLanguage('en')
    })
    i18next.removeResourceBundle('zh', 'translation')
  }
})

test.each([
  {
    language: 'en',
    resource: en,
    summary: 'Image width and height must both be multiples of 16',
  },
  {
    language: 'zh',
    resource: zh,
    summary: '图片宽度和高度都必须是 16 的整数倍',
  },
  {
    language: 'zh-TW',
    resource: zhTW,
    summary: '圖片寬度和高度都必須是 16 的整數倍',
  },
  {
    language: 'fr',
    resource: fr,
    summary:
      'La largeur et la hauteur de l’image doivent être des multiples de 16',
  },
  {
    language: 'ja',
    resource: ja,
    summary: '画像の幅と高さは両方とも 16 の倍数である必要があります',
  },
  {
    language: 'ru',
    resource: ru,
    summary: 'Ширина и высота изображения должны быть кратны 16',
  },
  {
    language: 'vi',
    resource: viLocale,
    summary: 'Chiều rộng và chiều cao ảnh đều phải là bội số của 16',
  },
])(
  'structured image failures use $language keys and preserve the original once',
  async ({ language, resource, summary }) => {
    const summaryKey = 'Image width and height must both be multiples of 16'
    const suggestionKey =
      'Adjust both image dimensions to multiples of 16 before submitting again.'
    const original =
      'The requested image size is invalid. Width and height must both be divisible by 16.'
    const failedTask = {
      ...task,
      media_type: 'image' as const,
      status: 'failed',
      error_summary: '图片宽度和高度都必须是 16 的整数倍',
      error_summary_key: summaryKey,
      error_suggestion: '请将图片宽度和高度都调整为 16 的整数倍后再提交。',
      error_suggestion_key: suggestionKey,
      error_detail: original,
      error_message: `图片宽度和高度都必须是 16 的整数倍\n处理建议：请将图片宽度和高度都调整为 16 的整数倍后再提交。\n原始错误：${original}`,
    }
    const previousResource = i18next.hasResourceBundle(language, 'translation')
      ? { ...i18next.getResourceBundle(language, 'translation') }
      : undefined
    i18next.addResourceBundle(
      language,
      'translation',
      resource.translation,
      true,
      true
    )
    try {
      render(<ImageTaskNotice task={failedTask} diagnostics />)
      await act(async () => {
        await i18next.changeLanguage(language)
      })
      const notice = screen.getByRole('status')
      expect(within(notice).getByText(summary)).toBeVisible()
      expect(within(notice).getByText(i18next.t(suggestionKey))).toBeVisible()
      expect(notice.textContent?.split(summary)).toHaveLength(2)
      expect(notice.textContent?.split(original)).toHaveLength(2)
      expect(
        within(notice).queryByText(failedTask.error_message)
      ).not.toBeInTheDocument()
    } finally {
      await act(async () => {
        await i18next.changeLanguage('en')
      })
      i18next.removeResourceBundle(language, 'translation')
      if (previousResource) {
        i18next.addResourceBundle(language, 'translation', previousResource)
      }
    }
  }
)

test('structured image failures without recovery advice show their original diagnostic once', () => {
  const original = 'The administrator stopped this task.'
  const summary = 'The task was manually terminated'
  const failedTask = {
    ...task,
    status: 'failed',
    error_summary: '任务已被手动终止',
    error_summary_key: summary,
    error_suggestion_key: '',
    error_detail: original,
    error_message: `任务已被手动终止\n原始错误：${original}`,
  }
  render(<ImageTaskNotice task={failedTask} diagnostics />)
  const notice = screen.getByRole('status')
  expect(within(notice).getByText(summary)).toBeVisible()
  expect(within(notice).getByText(original)).toBeVisible()
  expect(
    within(notice).queryByText(failedTask.error_message)
  ).not.toBeInTheDocument()
})

test('local routing dependency waits show readable decision and stage labels in public details', async () => {
  vi.mocked(getImageTask).mockResolvedValue({
    ...detail,
    results: [],
    task: {
      ...task,
      status: 'queued',
      error_code: 'routing_controls_unavailable',
      error_message: 'Image routing controls are temporarily unavailable',
      error_stage: 'routing',
      error_retryable: true,
      next_attempt_at: 1789600040,
      retry_decision: {
        version: 1,
        stage: 'routing',
        action: 'wait_local_dependency',
        reason: 'routing_controls_unavailable',
        rule: 'routing_controls_unavailable',
        used: 0,
        limit: 0,
        total_used: 0,
        total_limit: 4,
        recorded_at: 1789600009,
      },
    },
  })
  mount(
    <ImageTaskDetails
      id={task.id}
      admin={false}
      userId={101}
      canManage={false}
      onClose={vi.fn()}
      onManage={vi.fn()}
    />
  )
  expect(
    await screen.findByText('Waiting for image retry controls')
  ).toBeVisible()
  expect(screen.getByText('Scheduling')).toBeVisible()
  expect(
    screen.queryByText('routing_controls_unavailable')
  ).not.toBeInTheDocument()
})

test.each([false, true])(
  'video reconciliation distinguishes automatic checks from administrator review (manual=%s)',
  (manual) => {
    const checking = {
      ...task,
      media_type: 'video' as const,
      status: 'processing',
      billing_status: 'reserved',
      error_message: 'Reference media download timed out',
      video_reconciliation: {
        started_at: 1789600100,
        deadline_at: 1789601000,
        next_poll_at: manual ? 0 : 1789600200,
        manual_required: manual,
        reason: 'upstream_status_unconfirmed',
        revision: 1,
      },
    }
    render(<ImageTaskNotice task={checking} diagnostics />)
    const notice = screen.getByRole('status')
    expect(notice).toHaveTextContent(
      manual
        ? 'Video task requires administrator review'
        : 'Checking the existing video task'
    )
    expect(notice).toHaveTextContent(
      'Reserved quota is retained and no new generation will be submitted.'
    )
    expect(notice).toHaveTextContent('Reference media download timed out')
    expect(notice).toHaveTextContent(formatTimestampToDate(1789600100))
    expect(notice).toHaveTextContent(formatTimestampToDate(1789601000))
    expect(within(notice).queryByText('Total retries')).not.toBeInTheDocument()
    expect(within(notice).queryByText('Next retry')).not.toBeInTheDocument()
    if (manual) {
      expect(
        within(notice).queryByText('Next status check')
      ).not.toBeInTheDocument()
    } else {
      expect(notice).toHaveTextContent(formatTimestampToDate(1789600200))
      expect(within(notice).getByText('Next status check')).toBeVisible()
    }
  }
)

test.each([
  { source: 'list', manual: false, mobile: false },
  { source: 'details', manual: true, mobile: false },
  { source: 'list', manual: true, mobile: true },
])(
  'administrator can end a waiting video and refund only after confirmation from $source (manual=$manual, mobile=$mobile)',
  async ({ source, manual, mobile }) => {
    if (mobile) setMobileViewport()
    const checking: ImageTask = {
      ...task,
      media_type: 'video',
      status: 'processing',
      billing_status: 'reserved',
      can_resume: manual,
      termination_requires_reconciliation: true,
      error_message: 'Reference media download timed out',
      video_reconciliation: {
        started_at: 1789600100,
        deadline_at: 1789601000,
        next_poll_at: manual ? 0 : 1789600200,
        manual_required: manual,
        reason: 'Reference media download timed out',
        revision: 1,
      },
    }
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [checking],
      total: 1,
      pages: 1,
      stats: {},
    })
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      task: checking,
      results: [],
    })
    const user = userEvent.setup()
    mount(<ImageTaskCenter admin />)
    await screen.findByRole('button', { name: task.id })
    let scope: ReturnType<typeof within> = screen
    if (source === 'details') {
      await user.click(screen.getByRole('button', { name: task.id }))
      scope = within(
        await screen.findByRole('dialog', { name: 'Media task details' })
      )
    }
    expect(
      scope.getByText(manual ? '· Awaiting administrator review' : '· Waiting')
    ).toBeVisible()
    expect(scope.getByText('Reference media download timed out')).toBeVisible()
    await user.click(scope.getByRole('button', { name: 'End task and refund' }))
    const confirmation = await screen.findByRole('alertdialog', {
      name: 'End task and refund',
    })
    expect(confirmation).toHaveTextContent(
      'Verify the upstream task before continuing.'
    )
    expect(imageRequest).not.toHaveBeenCalled()
    await user.click(
      within(confirmation).getByRole('button', { name: 'End task and refund' })
    )
    await waitFor(() =>
      expect(imageRequest).toHaveBeenCalledWith(
        `/api/admin/media-tasks/${task.id}/terminate`,
        'POST',
        { confirm_upstream_checked: true }
      )
    )
  }
)

test('ordinary users see the waiting video failure reason without administrator refund actions', async () => {
  const checking: ImageTask = {
    ...task,
    media_type: 'video',
    status: 'processing',
    billing_status: 'reserved',
    can_resume: true,
    error_message: 'Reference media download timed out',
    error_detail: '',
    video_reconciliation: {
      started_at: 1789600100,
      deadline_at: 1789601000,
      next_poll_at: 0,
      manual_required: true,
      reason: '',
      revision: 1,
    },
  }
  vi.mocked(getImageTasks).mockResolvedValue({
    items: [checking],
    total: 1,
    pages: 1,
    stats: {},
  })
  vi.mocked(getImageTask).mockResolvedValue({
    ...detail,
    task: checking,
    results: [],
  })
  const user = userEvent.setup()
  mount(<ImageTaskCenter />)
  await screen.findByRole('button', { name: task.id })
  expect(screen.getByText('Reference media download timed out')).toBeVisible()
  expect(
    screen.queryByRole('button', {
      name: /End task and refund|Terminate|Check existing video task/,
    })
  ).not.toBeInTheDocument()
  await user.click(screen.getByRole('button', { name: task.id }))
  const details = await screen.findByRole('dialog', {
    name: 'Media task details',
  })
  expect(
    within(details).getByText('Reference media download timed out')
  ).toBeVisible()
  expect(
    within(details).queryByRole('button', {
      name: /End task and refund|Terminate|Check existing video task/,
    })
  ).not.toBeInTheDocument()
})

test.each([
  { status: 'queued', source: 'list', mobile: false },
  { status: 'invoking', source: 'details', mobile: false },
  { status: 'processing', source: 'list', mobile: true },
  { status: 'upstream_succeeded', source: 'details', mobile: true },
  { status: 'uploading', source: 'list', mobile: false },
  { status: 'billing_pending', source: 'details', mobile: false },
  { status: 'failed', source: 'list', mobile: true },
  {
    status: 'failed',
    source: 'details',
    mobile: false,
    billing_status: 'unknown',
  },
  { status: 'failed', source: 'list', mobile: false, billing_status: 'failed' },
  { status: 'expired', source: 'details', mobile: false },
  { status: 'storage_failed', source: 'list', mobile: false },
  { status: 'billing_failed', source: 'details', mobile: false },
  { status: 'execution_unknown', source: 'list', mobile: true },
])(
  'administrator can end and refund a $status video from $source after confirmation (mobile=$mobile)',
  async ({ status, source, mobile, billing_status }) => {
    if (mobile) setMobileViewport()
    const video: ImageTask = {
      ...task,
      media_type: 'video',
      status,
      billing_status: billing_status || 'reserved',
      result_expired: true,
      can_terminate: true,
    }
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [video],
      total: 1,
      pages: 1,
      stats: {},
    })
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      task: video,
      results: [],
    })
    const user = userEvent.setup()
    mount(<ImageTaskCenter admin />)
    await screen.findByRole('button', { name: task.id })
    let scope: ReturnType<typeof within> = screen
    if (source === 'details') {
      await user.click(screen.getByRole('button', { name: task.id }))
      scope = within(
        await screen.findByRole('dialog', { name: 'Media task details' })
      )
    }
    const terminate = scope.getByRole('button', {
      name: 'End task and refund',
    })
    expect(terminate).toHaveTextContent('End task and refund')
    await user.click(terminate)
    const confirmation = await screen.findByRole('alertdialog', {
      name: 'End task and refund',
    })
    expect(confirmation).toHaveTextContent(
      'This ends the unfinished task locally and refunds its remaining charge. It does not cancel the upstream task. Already refunded amounts will not be refunded again.'
    )
    expect(imageRequest).not.toHaveBeenCalled()
    await user.click(
      within(confirmation).getByRole('button', { name: 'End task and refund' })
    )
    await waitFor(() =>
      expect(imageRequest).toHaveBeenCalledWith(
        `/api/admin/media-tasks/${task.id}/terminate`,
        'POST',
        { confirm_upstream_checked: true }
      )
    )
    await waitFor(() =>
      expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument()
    )
  }
)

test('video refund reconciliation errors are translated and keep confirmation available for retry', async () => {
  const video = {
    ...task,
    media_type: 'video' as const,
    status: 'failed',
    billing_status: 'unknown',
  }
  vi.mocked(getImageTasks).mockResolvedValue({
    items: [video],
    total: 1,
    pages: 1,
    stats: {},
  })
  vi.mocked(imageRequest).mockRejectedValueOnce(
    new Error(
      'Media task refund requires reconciliation; retry after checking its billing'
    )
  )
  i18next.addResourceBundle('zh', 'translation', zh.translation)
  try {
    const user = userEvent.setup()
    mount(
      <>
        <Toaster />
        <ImageTaskCenter admin />
      </>
    )
    await user.click(
      await screen.findByRole('button', { name: 'End task and refund' })
    )
    const confirmation = await screen.findByRole('alertdialog', {
      name: 'End task and refund',
    })
    await act(async () => {
      await i18next.changeLanguage('zh')
    })
    await user.click(
      within(confirmation).getByRole('button', {
        name: zh.translation['End task and refund'],
      })
    )
    expect(
      await screen.findByText('任务退款需要核对，请检查计费后重试')
    ).toBeVisible()
    expect(confirmation).toBeInTheDocument()
    expect(
      within(confirmation).getByRole('button', {
        name: zh.translation['End task and refund'],
      })
    ).toBeEnabled()
  } finally {
    await act(async () => {
      await i18next.changeLanguage('en')
    })
    i18next.removeResourceBundle('zh', 'translation')
  }
})

test.each([
  {
    admin: false,
    canManage: true,
    manual: true,
    resumable: true,
    allowed: false,
  },
  {
    admin: true,
    canManage: false,
    manual: true,
    resumable: true,
    allowed: false,
  },
  {
    admin: true,
    canManage: true,
    manual: false,
    resumable: true,
    allowed: false,
  },
  {
    admin: true,
    canManage: true,
    manual: true,
    resumable: false,
    allowed: false,
  },
  {
    admin: true,
    canManage: true,
    manual: true,
    resumable: true,
    allowed: true,
  },
])(
  'video reconciliation recovery requires administrator management and a manual check: %j',
  ({ admin, canManage, manual, resumable, allowed }) => {
    const checking = {
      ...task,
      media_type: 'video' as const,
      status: 'processing',
      can_resume: resumable,
      video_reconciliation: {
        started_at: 1789600100,
        deadline_at: 1789601000,
        next_poll_at: 0,
        manual_required: manual,
        reason: 'upstream_status_unconfirmed',
        revision: 1,
      },
    }
    expect(imageTaskCanResume(checking, admin, canManage)).toBe(allowed)
  }
)

test.each(['list', 'details', 'upstream-result'])(
  'video reconciliation recovery confirms checking the existing job from %s',
  async (source) => {
    const checking = {
      ...task,
      media_type: 'video' as const,
      status: 'processing',
      billing_status: 'reserved',
      can_resume: true,
      video_reconciliation: {
        started_at: 1789600100,
        deadline_at: 1789601000,
        next_poll_at: 0,
        manual_required: true,
        reason: 'upstream_status_unconfirmed',
        revision: 1,
      },
    }
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [checking],
      total: 1,
      pages: 1,
      stats: {},
    })
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      task: checking,
      results:
        source === 'upstream-result'
          ? [{ ...detail.results[0], source: 'upstream' }]
          : [],
    })
    const user = userEvent.setup()
    mount(<ImageTaskCenter admin />)
    await screen.findByRole('button', { name: task.id })
    if (source !== 'list') {
      await user.click(screen.getByRole('button', { name: task.id }))
      await screen.findByRole('dialog', { name: 'Media task details' })
    }
    await user.click(
      await screen.findByRole('button', {
        name:
          source === 'upstream-result'
            ? 'Refresh link'
            : 'Check existing video task',
      })
    )
    const confirmation = await screen.findByRole('alertdialog', {
      name: 'Check existing video task',
    })
    expect(confirmation).toHaveTextContent(
      'Check the existing upstream video task again. Reserved quota is retained and no new generation will be submitted.'
    )
    expect(imageRequest).not.toHaveBeenCalled()
    await user.click(
      within(confirmation).getByRole('button', { name: 'Continue' })
    )
    await waitFor(() =>
      expect(imageRequest).toHaveBeenCalledWith(
        `/api/admin/media-tasks/${task.id}/resume`,
        'POST',
        {}
      )
    )
  }
)

test.each([false, true])(
  'quota uncertainty prevents ordinary user recovery in lists and details (mobile=%s)',
  async (mobile) => {
    if (mobile) setMobileViewport()
    const paused = {
      ...task,
      status: 'billing_failed',
      error_code: 'billing_quota_uncertain',
      can_resume: true,
    }
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [paused],
      total: 1,
      pages: 1,
      stats: {},
    })
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      task: paused,
      results: [],
    })
    mount(<ImageTaskCenter />)
    await screen.findByRole('button', { name: task.id })
    expect(
      screen.queryByRole('button', { name: 'Resume' })
    ).not.toBeInTheDocument()
    const user = userEvent.setup()
    await user.click(screen.getByRole('button', { name: task.id }))
    const details = await screen.findByRole('dialog', {
      name: 'Media task details',
    })
    await within(details).findByText('Studio key')
    expect(
      screen.queryByRole('button', { name: 'Resume' })
    ).not.toBeInTheDocument()
    expect(imageRequest).not.toHaveBeenCalled()
  }
)

test.each([
  { source: 'list', code: 'billing_quota_uncertain', confirmQuota: true },
  { source: 'details', code: 'billing_quota_uncertain', confirmQuota: true },
  { source: 'list', code: 'storage_failed', confirmQuota: false },
])(
  'administrator quota uncertainty recovery requires explicit confirmation without changing ordinary post-processing recovery ($source/$code)',
  async ({ source, code, confirmQuota }) => {
    const paused = {
      ...task,
      status: 'billing_failed',
      error_code: code,
      can_resume: true,
    }
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [paused],
      total: 1,
      pages: 1,
      stats: {},
    })
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      task: paused,
      results: [],
    })
    mount(<ImageTaskCenter admin />)
    await screen.findByRole('button', { name: task.id })
    const user = userEvent.setup()
    if (source === 'details') {
      await user.click(screen.getByRole('button', { name: task.id }))
      await screen.findByRole('dialog', { name: 'Media task details' })
    }
    await user.click(await screen.findByRole('button', { name: 'Resume' }))
    const confirmation = await screen.findByRole('alertdialog', {
      name: 'Resume media post-processing',
    })
    if (confirmQuota) {
      expect(
        within(confirmation).getByText(
          /Ask an administrator to reconcile the quota reservation before trying again\./
        )
      ).toBeVisible()
    } else {
      expect(
        within(confirmation).queryByText(/Ask an administrator to reconcile/)
      ).not.toBeInTheDocument()
    }
    expect(imageRequest).not.toHaveBeenCalled()
    await user.click(
      within(confirmation).getByRole('button', { name: 'Continue' })
    )
    await waitFor(() =>
      expect(imageRequest).toHaveBeenCalledWith(
        `/api/admin/media-tasks/${task.id}/resume`,
        'POST',
        confirmQuota ? { confirm_quota_reconciled: true } : {}
      )
    )
  }
)

test('administrator can apply the Unknown billing status filter', async () => {
  const user = userEvent.setup()
  mount(<ImageTaskCenter admin />)
  await screen.findByRole('button', { name: task.id })

  await user.click(screen.getByRole('button', { name: 'More filters' }))
  await user.click(screen.getByRole('combobox', { name: 'Billing status' }))
  await user.click(screen.getByRole('option', { name: 'Unknown' }))
  await user.click(screen.getByRole('button', { name: 'Apply filters' }))

  await waitFor(() =>
    expect(
      vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('billing_status')
    ).toBe('unknown')
  )
})

test('billing reconciliation options submit their exact billing status filters', async () => {
  const user = userEvent.setup()
  mount(<ImageTaskCenter admin />)
  await screen.findByRole('button', { name: task.id })
  await user.click(screen.getByRole('button', { name: 'More filters' }))

  for (const [label, value] of [
    ['Pre-consumed', 'reserved'],
    ['Confirming billing', 'reserving'],
    ['Settled', 'settled'],
    ['Refunded', 'refunded'],
  ]) {
    await user.click(screen.getByRole('combobox', { name: 'Billing status' }))
    await user.click(screen.getByRole('option', { name: label }))
    await user.click(screen.getByRole('button', { name: 'Apply filters' }))
    await waitFor(() =>
      expect(
        vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('billing_status')
      ).toBe(value)
    )
  }
})

test.each([{ mobile: false }, { mobile: true }])(
  'administrator sees the unsettled video shortcut next to and before auto refresh (mobile=$mobile)',
  async ({ mobile }) => {
    if (mobile) setMobileViewport()
    mount(<ImageTaskCenter admin />)
    await screen.findByRole('button', { name: task.id })

    const shortcut = screen.getByRole('button', {
      name: 'Unsettled video charges',
    })
    const autoRefresh = screen.getByRole('button', { name: 'Auto refresh' })

    expect(shortcut.nextElementSibling).toBe(autoRefresh)
  }
)

test('reserved amounts use configured quota units and distinguish zero from unavailable totals', async () => {
  const previousCurrency = useSystemConfigStore.getState().config.currency
  try {
    useSystemConfigStore.getState().setConfig({
      currency: { ...previousCurrency, quotaPerUnit: 1000000 },
    })
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [task],
      total: 1,
      pages: 1,
      stats: { quota: 28800000 },
    })
    const user = userEvent.setup()
    mount(<ImageTaskCenter admin />)
    await screen.findByRole('button', { name: task.id })
    await user.click(
      screen.getByRole('button', { name: 'Unsettled video charges' })
    )
    const statistics = screen.getByLabelText('Task statistics')
    expect(await within(statistics).findByText('$28.8')).toBeVisible()
    for (const [quota, expected] of [
      [0, '$0'],
      [null, '—'],
    ] as const) {
      vi.mocked(getImageTasks).mockResolvedValue({
        items: [],
        total: 0,
        pages: 0,
        stats: { quota },
      })
      await user.click(screen.getByRole('button', { name: 'Refresh' }))
      await waitFor(() =>
        expect(
          within(statistics).getByText('Pre-consumed amount').nextElementSibling
        ).toHaveTextContent(expected)
      )
    }
  } finally {
    useSystemConfigStore.getState().setConfig({ currency: previousCurrency })
  }
})

test.each([
  { admin: false, mobile: false },
  { admin: true, mobile: false },
  { admin: false, mobile: true },
  { admin: true, mobile: true },
])(
  'unsettled video shortcut preserves applied filters and shows the complete reserved amount (admin=$admin mobile=$mobile)',
  async ({ admin, mobile }) => {
    if (mobile) setMobileViewport()
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [
        {
          ...task,
          media_type: 'video',
          billing_status: 'reserved',
          cost: 0.12,
        },
      ],
      total: 45,
      pages: 3,
      stats: { quota: 28800000, succeeded_cost: 1680.35 },
    })
    const user = userEvent.setup()
    mount(<ImageTaskCenter admin={admin} />)
    await screen.findByRole('button', { name: task.id })
    const initialParams = new URLSearchParams(
      vi.mocked(getImageTasks).mock.calls[0]?.[1]
    )
    const statistics = screen.getByLabelText('Task statistics')
    expect(within(statistics).getByText('$1680.35')).toBeVisible()
    expect(
      screen.queryByText(
        'Reserved video charges are included in net deductions and excluded from successful task cost. Totals follow the selected date range.'
      )
    ).not.toBeInTheDocument()
    await user.type(screen.getByLabelText('Search tasks'), 'applied-city')
    await user.click(screen.getByRole('combobox', { name: 'Status' }))
    await user.click(screen.getByRole('option', { name: 'Failed' }))
    if (admin) {
      await user.click(screen.getByRole('combobox', { name: 'Platform' }))
      await user.click(screen.getByRole('option', { name: 'OpenAI' }))
    }
    await user.click(screen.getByRole('button', { name: 'More filters' }))
    await user.type(screen.getByLabelText('Group'), 'applied-group')
    await user.click(screen.getByRole('combobox', { name: 'Media type' }))
    await user.click(screen.getByRole('option', { name: 'Image' }))
    await user.click(screen.getByRole('combobox', { name: 'Request type' }))
    await user.click(screen.getByRole('option', { name: 'Text to image' }))
    await user.click(screen.getByRole('button', { name: 'Apply filters' }))
    await waitFor(() =>
      expect(vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('group')).toBe(
        'applied-group'
      )
    )
    await user.click(screen.getByRole('button', { name: 'Go to next page' }))
    await waitFor(() =>
      expect(vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('page')).toBe(
        '2'
      )
    )
    if (admin) {
      await user.click(
        screen.getByRole('checkbox', { name: `Select task ${task.id}` })
      )
    }
    await user.clear(screen.getByLabelText('Search tasks'))
    await user.type(screen.getByLabelText('Search tasks'), 'unapplied-city')
    const shortcut = screen.getByRole('button', {
      name: 'Unsettled video charges',
    })
    expect(shortcut).toHaveAttribute('aria-pressed', 'false')
    await user.click(shortcut)
    await waitFor(() =>
      expect(
        vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('billing_status')
      ).toBe('reserved')
    )
    const params = vi.mocked(getImageTasks).mock.calls.at(-1)?.[1]
    expect(params?.get('media_type')).toBe('video')
    expect(params?.get('q')).toBe('applied-city')
    expect(params?.get('group')).toBe('applied-group')
    expect(params?.get('platform')).toBe(admin ? 'openai' : null)
    expect(params?.has('status')).toBe(false)
    expect(params?.has('request_type')).toBe(false)
    expect(params?.get('page')).toBe('1')
    for (const key of ['start_date', 'end_date', 'timezone']) {
      expect(params?.get(key)).toBe(initialParams.get(key))
    }
    expect(screen.getByLabelText('Search tasks')).toHaveValue('applied-city')
    expect(shortcut).toHaveAttribute('aria-pressed', 'true')
    expect(
      within(statistics).getByText('Pre-consumed amount').nextElementSibling
    ).toHaveTextContent('$57.6')
    expect(
      within(statistics).queryByText('Successful task cost')
    ).not.toBeInTheDocument()
    expect(
      screen.getByText(
        'Reserved video charges are included in net deductions and excluded from successful task cost. Totals follow the selected date range.'
      )
    ).toBeVisible()
    if (admin) {
      expect(
        screen.getByRole('checkbox', { name: `Select task ${task.id}` })
      ).not.toBeChecked()
    }
    await user.click(screen.getByRole('button', { name: 'Reset' }))
    await waitFor(() =>
      expect(
        vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].has('billing_status')
      ).toBe(false)
    )
    expect(shortcut).toHaveAttribute('aria-pressed', 'false')
    expect(
      within(statistics).getByText('Successful task cost').nextElementSibling
    ).toHaveTextContent('$1680.35')
    expect(
      screen.queryByText(
        'Reserved video charges are included in net deductions and excluded from successful task cost. Totals follow the selected date range.'
      )
    ).not.toBeInTheDocument()
  }
)

test.each([false, true])(
  'administrator configured platforms stay visible and apply from page one (mobile=%s)',
  async (mobile) => {
    if (mobile) setMobileViewport()
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [task],
      total: 45,
      pages: 3,
      stats: {},
    })
    const user = userEvent.setup()
    mount(<ImageTaskCenter admin />)
    await screen.findByRole('button', { name: task.id })
    const platform = screen.getByRole('combobox', { name: 'Platform' })
    expect(platform).toBeVisible()
    expect(platform).toHaveTextContent('All')
    expect(vi.mocked(getMediaTaskPlatforms).mock.calls.at(-1)?.[0]).toBe(true)
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
    if (!mobile) {
      expect(
        screen.getByRole('button', { name: /^More filters/ })
      ).toHaveAttribute('aria-expanded', 'false')
    }
    await user.click(screen.getByRole('button', { name: 'Go to next page' }))
    await waitFor(() =>
      expect(vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('page')).toBe(
        '2'
      )
    )
    await user.click(
      screen.getAllByRole('checkbox', { name: `Select task ${task.id}` })[0]
    )

    for (const option of [
      { label: 'Gemini', value: 'gemini', previous: null },
      { label: 'OpenAI', value: 'openai', previous: 'gemini' },
      { label: 'azure', value: 'azure', previous: 'openai' },
      { label: 'kling', value: 'kling', previous: 'azure' },
      { label: 'All', value: null, previous: 'kling' },
    ]) {
      await user.click(platform)
      expect(
        screen.getAllByRole('option').map((item) => item.textContent)
      ).toEqual(['All', 'azure', 'Gemini', 'kling', 'OpenAI'])
      if (option.value === 'openai') {
        await user.keyboard('{End}{Enter}')
      } else {
        await user.click(screen.getByRole('option', { name: option.label }))
      }
      expect(platform).toHaveTextContent(option.label)
      expect(
        vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('platform')
      ).toBe(option.previous)
      await user.click(screen.getByRole('button', { name: 'Apply filters' }))
      await waitFor(() =>
        expect(
          vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('platform')
        ).toBe(option.value)
      )
      expect(vi.mocked(getImageTasks).mock.calls.at(-1)?.[0]).toBe(true)
      expect(vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('page')).toBe(
        '1'
      )
      expect(
        screen.getAllByRole('checkbox', { name: `Select task ${task.id}` })[0]
      ).not.toBeChecked()
    }
  }
)

test.each([
  { configured: [], labels: ['All'] },
  { configured: ['azure'], labels: ['All', 'azure'] },
])(
  'configured=$configured omits unconfigured platforms even when the current page has OpenAI tasks',
  async ({ configured, labels }) => {
    vi.mocked(getMediaTaskPlatforms).mockResolvedValue(configured)
    const user = userEvent.setup()
    mount(<ImageTaskCenter admin />)
    await screen.findByRole('button', { name: task.id })
    await user.click(screen.getByRole('combobox', { name: 'Platform' }))
    expect(
      screen.getAllByRole('option').map((item) => item.textContent)
    ).toEqual(labels)
  }
)

test('platform selection waits for configured options to load', async () => {
  let complete!: (platforms: string[]) => void
  vi.mocked(getMediaTaskPlatforms).mockReturnValue(
    new Promise<string[]>((resolve) => {
      complete = resolve
    })
  )
  const user = userEvent.setup()
  mount(<ImageTaskCenter admin />)
  await screen.findByRole('button', { name: task.id })
  const platform = screen.getByRole('combobox', { name: 'Platform' })
  expect(platform).toBeDisabled()
  complete(['gemini'])
  await waitFor(() => expect(platform).toBeEnabled())
  await user.click(platform)
  expect(screen.getAllByRole('option').map((item) => item.textContent)).toEqual(
    ['All', 'Gemini']
  )
})

test('platform lookup failure is visible without inventing configured options', async () => {
  vi.mocked(getMediaTaskPlatforms).mockRejectedValue(
    new Error('Platform lookup unavailable')
  )
  const user = userEvent.setup()
  mount(<ImageTaskCenter admin />)
  expect(await screen.findByRole('alert')).toHaveTextContent(
    'Platform lookup unavailable'
  )
  await user.click(screen.getByRole('combobox', { name: 'Platform' }))
  expect(screen.getAllByRole('option').map((item) => item.textContent)).toEqual(
    ['All']
  )
})

test('refresh reloads platform options after the configured channels change', async () => {
  vi.mocked(getMediaTaskPlatforms).mockResolvedValueOnce(['openai'])
  const user = userEvent.setup()
  mount(<ImageTaskCenter admin />)
  await screen.findByRole('button', { name: task.id })
  const platform = screen.getByRole('combobox', { name: 'Platform' })
  await user.click(platform)
  expect(screen.getByRole('option', { name: 'OpenAI' })).toBeVisible()
  await user.keyboard('{Escape}')
  vi.mocked(getMediaTaskPlatforms).mockResolvedValue(['azure'])
  await user.click(screen.getByRole('button', { name: 'Refresh' }))
  await user.click(platform)
  expect(await screen.findByRole('option', { name: 'azure' })).toBeVisible()
  expect(
    screen.queryByRole('option', { name: 'OpenAI' })
  ).not.toBeInTheDocument()
})

test.each([
  { admin: true, mobile: false },
  { admin: false, mobile: true },
])(
  'floating refresh is absent for admin=$admin mobile=$mobile',
  async ({ admin, mobile }) => {
    if (mobile) setMobileViewport()
    mount(<ImageTaskCenter admin={admin} />)
    await screen.findByRole('button', { name: task.id })
    expect(
      screen.queryByRole('button', { name: 'Refresh · Media task center' })
    ).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Refresh' })).toBeVisible()
  }
)

test('mobile administrator floating refresh shares loading, failure recovery and both refresh requests', async () => {
  setMobileViewport()
  const user = userEvent.setup()
  mount(<ImageTaskCenter admin />)
  const floating = await screen.findByRole('button', {
    name: 'Refresh · Media task center',
  })
  const header = screen.getByRole('button', { name: 'Refresh' })
  await waitFor(() => expect(floating).toBeEnabled())
  let finishTasks!: (value: Awaited<ReturnType<typeof getImageTasks>>) => void
  let failPlatforms!: (reason: Error) => void
  vi.mocked(getImageTasks).mockReturnValueOnce(
    new Promise((resolve) => {
      finishTasks = resolve
    })
  )
  vi.mocked(getMediaTaskPlatforms).mockReturnValueOnce(
    new Promise((_, reject) => {
      failPlatforms = reject
    })
  )

  await user.click(floating)
  for (const button of [floating, header]) {
    await waitFor(() => expect(button).toBeDisabled())
    expect(button).toHaveAttribute('aria-busy', 'true')
    expect(button.querySelector('svg')).toHaveClass('animate-spin')
  }
  await user.click(floating)
  expect(getImageTasks).toHaveBeenCalledTimes(2)
  expect(getMediaTaskPlatforms).toHaveBeenCalledTimes(2)
  await act(async () => {
    finishTasks({ items: [task], total: 1, pages: 1, stats: {} })
  })
  expect(floating).toBeDisabled()
  await act(async () => {
    failPlatforms(new Error('Platform refresh unavailable'))
  })
  await waitFor(() => expect(floating).toBeEnabled())
  expect(floating).toHaveAttribute('aria-busy', 'false')
  expect(header).toBeEnabled()
  expect(screen.getByRole('alert')).toHaveTextContent(
    'Platform refresh unavailable'
  )
  await user.click(floating)
  await waitFor(() => expect(getImageTasks).toHaveBeenCalledTimes(3))
  expect(getMediaTaskPlatforms).toHaveBeenCalledTimes(3)
  await waitFor(() => expect(floating).toBeEnabled())
})

test('mobile administrator floating refresh yields to filter and task detail dialogs', async () => {
  setMobileViewport()
  const user = userEvent.setup()
  mount(<ImageTaskCenter admin />)
  const buttonName = 'Refresh · Media task center'
  expect(await screen.findByRole('button', { name: buttonName })).toBeVisible()
  await user.click(screen.getByRole('button', { name: 'More filters' }))
  expect(
    screen.queryByRole('button', { name: buttonName })
  ).not.toBeInTheDocument()
  await user.keyboard('{Escape}')
  expect(await screen.findByRole('button', { name: buttonName })).toBeVisible()
  await user.click(screen.getByRole('button', { name: task.id }))
  await screen.findByRole('dialog')
  expect(
    screen.queryByRole('button', { name: buttonName })
  ).not.toBeInTheDocument()
  await user.keyboard('{Escape}')
  expect(await screen.findByRole('button', { name: buttonName })).toBeVisible()
})

test('mobile administrator floating refresh yields to bulk selection and returns when cleared', async () => {
  setMobileViewport()
  const user = userEvent.setup()
  mount(<ImageTaskCenter admin />)
  const buttonName = 'Refresh · Media task center'
  expect(await screen.findByRole('button', { name: buttonName })).toBeVisible()
  const selection = await screen.findByRole('checkbox', {
    name: 'Select current page',
  })
  await user.click(selection)
  expect(
    screen.queryByRole('button', { name: buttonName })
  ).not.toBeInTheDocument()
  expect(
    screen.getByRole('button', { name: 'Terminate selected' })
  ).toBeEnabled()
  expect(screen.getByRole('button', { name: 'Refresh' })).toBeVisible()
  await user.click(selection)
  expect(await screen.findByRole('button', { name: buttonName })).toBeVisible()
})

test.each([false, true])(
  'admin=%s manual refresh waits for tasks and administrator platform requests',
  async (admin) => {
    const user = userEvent.setup()
    mount(<ImageTaskCenter admin={admin} />)
    await screen.findByRole('button', { name: task.id })
    const refresh = screen.getByRole('button', { name: 'Refresh' })
    await waitFor(() => expect(refresh).toBeEnabled())
    let finishTasks!: (value: Awaited<ReturnType<typeof getImageTasks>>) => void
    let finishPlatforms!: (value: string[]) => void
    vi.mocked(getImageTasks).mockReturnValueOnce(
      new Promise((resolve) => {
        finishTasks = resolve
      })
    )
    if (admin) {
      vi.mocked(getMediaTaskPlatforms).mockReturnValueOnce(
        new Promise((resolve) => {
          finishPlatforms = resolve
        })
      )
    }

    await user.click(refresh)
    await waitFor(() => expect(refresh).toHaveAttribute('aria-busy', 'true'))
    expect(refresh).toBeDisabled()
    expect(refresh.querySelector('svg')).toHaveClass('animate-spin')
    await user.click(refresh)
    expect(getImageTasks).toHaveBeenCalledTimes(2)
    expect(getMediaTaskPlatforms).toHaveBeenCalledTimes(admin ? 2 : 0)

    await act(async () => {
      finishTasks({ items: [task], total: 1, pages: 1, stats: {} })
    })
    if (admin) {
      expect(refresh).toHaveAttribute('aria-busy', 'true')
      expect(refresh).toBeDisabled()
      await act(async () => {
        finishPlatforms(['azure'])
      })
    }
    await waitFor(() => expect(refresh).toBeEnabled())
    expect(refresh).toHaveAttribute('aria-busy', 'false')
    expect(refresh.querySelector('svg')).not.toHaveClass('animate-spin')
  }
)

test.each([
  { admin: false, source: 'tasks' },
  { admin: true, source: 'tasks' },
  { admin: true, source: 'platforms' },
])(
  'admin=$admin $source request failure clears manual refresh loading and permits retry',
  async ({ admin, source }) => {
    const user = userEvent.setup()
    mount(<ImageTaskCenter admin={admin} />)
    await screen.findByRole('button', { name: task.id })
    const refresh = screen.getByRole('button', { name: 'Refresh' })
    await waitFor(() => expect(refresh).toBeEnabled())
    let fail!: (reason: Error) => void
    const pending = new Promise<never>((_, reject) => {
      fail = reject
    })
    if (source === 'tasks') {
      vi.mocked(getImageTasks).mockReturnValueOnce(pending)
    } else {
      vi.mocked(getMediaTaskPlatforms).mockReturnValueOnce(pending)
    }

    await user.click(refresh)
    await waitFor(() => expect(refresh).toBeDisabled())
    await act(async () => {
      fail(new Error('Refresh unavailable'))
    })
    await waitFor(() => expect(refresh).toBeEnabled())
    expect(refresh).toHaveAttribute('aria-busy', 'false')
    expect(refresh.querySelector('svg')).not.toHaveClass('animate-spin')
    await user.click(refresh)
    await waitFor(() => expect(getImageTasks).toHaveBeenCalledTimes(3))
    await waitFor(() => expect(refresh).toBeEnabled())
  }
)

test.each([false, true])(
  'admin=%s dark mode auto refresh shows enabled status and a countdown that follows polling',
  async (admin) => {
    if (admin) setMobileViewport()
    mount(<ImageTaskCenter admin={admin} />)
    await screen.findByRole('button', { name: task.id })
    const refresh = screen.getByRole('button', { name: 'Refresh' })
    await waitFor(() => expect(refresh).toBeEnabled())
    const autoRefresh = screen.getByRole('button', { name: 'Auto refresh' })
    expect(autoRefresh).toHaveAttribute('aria-pressed', 'false')
    document.documentElement.classList.add('dark')
    vi.useFakeTimers({ toFake: ['Date', 'setInterval', 'clearInterval'] })
    try {
      fireEvent.click(autoRefresh)
      expect(autoRefresh).toHaveAttribute('aria-pressed', 'true')
      expect(autoRefresh).toHaveClass('bg-primary', 'text-primary-foreground')
      expect(autoRefresh).toHaveTextContent('Auto refresh enabled')
      expect(autoRefresh).toHaveTextContent('10s')
      await act(async () => {
        await vi.advanceTimersByTimeAsync(1000)
      })
      expect(autoRefresh).toHaveTextContent('9s')
      let finishTasks!: (
        value: Awaited<ReturnType<typeof getImageTasks>>
      ) => void
      vi.mocked(getImageTasks).mockReturnValueOnce(
        new Promise((resolve) => {
          finishTasks = resolve
        })
      )
      await act(async () => {
        await vi.advanceTimersByTimeAsync(9000)
      })
      expect(getImageTasks).toHaveBeenCalledTimes(2)
      await waitFor(() =>
        expect(autoRefresh).toHaveTextContent('Refreshing...')
      )
      expect(refresh).toHaveAttribute('aria-busy', 'true')
      await act(async () => {
        finishTasks({ items: [task], total: 1, pages: 1, stats: {} })
      })
      await waitFor(() => expect(autoRefresh).toHaveTextContent('10s'))
      await act(async () => {
        await vi.advanceTimersByTimeAsync(3000)
      })
      expect(autoRefresh).toHaveTextContent('7s')
      fireEvent.click(refresh)
      await waitFor(() => expect(getImageTasks).toHaveBeenCalledTimes(3))
      await waitFor(() => expect(autoRefresh).toHaveTextContent('10s'))

      fireEvent.click(autoRefresh)
      expect(autoRefresh).toHaveAttribute('aria-pressed', 'false')
      expect(autoRefresh).toHaveTextContent(/^Auto refresh$/)
      await act(async () => {
        await vi.advanceTimersByTimeAsync(11000)
      })
      expect(getImageTasks).toHaveBeenCalledTimes(3)
      fireEvent.click(autoRefresh)
      expect(autoRefresh).toHaveTextContent('10s')
      fireEvent.click(autoRefresh)
    } finally {
      document.documentElement.classList.remove('dark')
      vi.useRealTimers()
    }
  }
)

test.each([false, true])(
  'mobile=%s reset clears the platform along with other filters',
  async (mobile) => {
    if (mobile) setMobileViewport()
    const user = userEvent.setup()
    mount(<ImageTaskCenter admin />)
    await screen.findByRole('button', { name: task.id })
    const platform = screen.getByRole('combobox', { name: 'Platform' })
    await user.click(platform)
    await user.click(screen.getByRole('option', { name: 'OpenAI' }))
    await user.type(screen.getByLabelText('Search tasks'), 'flare')
    await user.click(screen.getByRole('button', { name: 'Apply filters' }))
    await waitFor(() =>
      expect(
        vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('platform')
      ).toBe('openai')
    )
    if (mobile) {
      await user.click(screen.getByRole('button', { name: 'More filters' }))
      const dialog = await screen.findByRole('dialog', { name: 'More filters' })
      expect(
        within(dialog).queryByRole('combobox', { name: 'Platform' })
      ).not.toBeInTheDocument()
    }
    await user.click(screen.getByRole('button', { name: 'Reset' }))
    if (mobile) {
      await user.click(screen.getByRole('button', { name: 'Close' }))
      await waitFor(() =>
        expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
      )
    }
    expect(platform).toHaveTextContent('All')
    expect(screen.getByLabelText('Search tasks')).toHaveValue('')
    await waitFor(() =>
      expect(
        vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].has('platform')
      ).toBe(false)
    )
    expect(vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].has('q')).toBe(false)
  }
)

test.each([
  { admin: false, mobile: false },
  { admin: true, mobile: false },
  { admin: false, mobile: true },
  { admin: true, mobile: true },
])(
  'admin=$admin mobile=$mobile keeps dates together outside advanced filters and applies a date-only range',
  async ({ admin, mobile }) => {
    if (mobile) setMobileViewport()
    const user = userEvent.setup()
    mount(<ImageTaskCenter admin={admin} />)
    await screen.findByRole('button', { name: task.id })
    expect(screen.getByRole('combobox', { name: 'Status' })).toBeVisible()
    expect(
      screen.queryByRole('combobox', { name: 'Media type' })
    ).not.toBeInTheDocument()
    expect(screen.queryByLabelText('Provider')).not.toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: /^Date Range:/ }))
    const start = screen.getByLabelText('Start date')
    const end = screen.getByLabelText('End date')
    expect(start).toHaveAttribute('type', 'date')
    expect(end).toHaveAttribute('type', 'date')
    fireEvent.change(start, { target: { value: '2026-09-01' } })
    fireEvent.change(end, { target: { value: '2026-09-30' } })
    await user.click(screen.getByRole('button', { name: 'Confirm' }))
    expect(
      screen.getByRole('button', { name: /^Date Range:/ })
    ).toHaveTextContent('2026-09-01 ~ 2026-09-30')
    expect(
      vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('start_date')
    ).not.toBe('2026-09-01')
    await user.click(screen.getByRole('button', { name: 'Apply filters' }))
    await waitFor(() =>
      expect(
        vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('start_date')
      ).toBe('2026-09-01')
    )
    const params = vi.mocked(getImageTasks).mock.calls.at(-1)?.[1]
    expect(params?.get('end_date')).toBe('2026-09-30')
    expect(params?.get('timezone')).toBe(
      Intl.DateTimeFormat().resolvedOptions().timeZone
    )
    await user.click(screen.getByRole('button', { name: 'More filters' }))
    expect(screen.getByLabelText('Model')).toBeVisible()
    expect(screen.queryByLabelText('Start date')).not.toBeInTheDocument()
    expect(screen.queryByLabelText('End date')).not.toBeInTheDocument()
  }
)

test('date presets keep query drafts until applied, reject reversed dates and reset to today', async () => {
  vi.useFakeTimers({ toFake: ['Date'] })
  vi.setSystemTime(new Date(2026, 9, 13, 12))
  try {
    const user = userEvent.setup()
    mount(<ImageTaskCenter />)
    await screen.findByRole('button', { name: /^Date Range:/ })
    await user.click(screen.getByRole('button', { name: /^Date Range:/ }))
    await user.click(screen.getByRole('button', { name: '7 Days' }))
    expect(
      screen.getByRole('button', { name: /^Date Range:/ })
    ).toHaveTextContent('2026-10-07 ~ 2026-10-13')
    expect(
      vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('start_date')
    ).toBe('2026-10-13')
    await user.click(screen.getByRole('button', { name: 'Apply filters' }))
    await waitFor(() =>
      expect(
        vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('start_date')
      ).toBe('2026-10-07')
    )
    await user.click(screen.getByRole('button', { name: /^Date Range:/ }))
    fireEvent.change(screen.getByLabelText('Start date'), {
      target: { value: '2026-10-14' },
    })
    expect(screen.getByRole('button', { name: 'Confirm' })).toBeDisabled()
    fireEvent.change(screen.getByLabelText('End date'), {
      target: { value: '2026-10-15' },
    })
    expect(screen.getByRole('button', { name: 'Confirm' })).toBeEnabled()
    await user.keyboard('{Escape}')
    expect(
      screen.getByRole('button', { name: /^Date Range:/ })
    ).toHaveTextContent('2026-10-07 ~ 2026-10-13')
    await user.click(screen.getByRole('button', { name: 'Reset' }))
    expect(
      screen.getByRole('button', { name: /^Date Range:/ })
    ).toHaveTextContent('2026-10-13')
    await waitFor(() =>
      expect(
        vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('start_date')
      ).toBe('2026-10-13')
    )
    expect(
      vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('end_date')
    ).toBe('2026-10-13')
  } finally {
    vi.useRealTimers()
  }
})

test('keeps primary filters visible while advanced fields start collapsed and preserve drafts', async () => {
  const user = userEvent.setup()
  mount(<ImageTaskCenter admin />)
  await screen.findAllByText('Sunburst upstream')
  expect(screen.getByLabelText('Search tasks')).toBeVisible()
  expect(screen.queryByLabelText('Start date')).not.toBeInTheDocument()
  expect(screen.getByRole('button', { name: /^More filters/ })).toHaveAttribute(
    'aria-expanded',
    'false'
  )
  await user.type(screen.getByLabelText('Search tasks'), 'city')
  await user.click(screen.getByRole('button', { name: /^More filters/ }))
  await user.type(screen.getByLabelText('Model'), 'flare')
  await user.click(screen.getByRole('button', { name: /^More filters/ }))
  expect(screen.getByLabelText('Search tasks')).toHaveValue('city')
  await user.click(screen.getByRole('button', { name: 'Apply filters' }))
  await waitFor(() =>
    expect(vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('model')).toBe(
      'flare'
    )
  )
  await user.click(screen.getByRole('button', { name: /^More filters/ }))
  expect(screen.getByLabelText('Model')).toHaveValue('flare')
  const statistics = screen.getByLabelText('Task statistics')
  expect(statistics).toHaveTextContent('Success rate96.0%')
  expect(statistics).toHaveTextContent('Processing35')
  expect(statistics).not.toHaveTextContent('500')
  expect(screen.getAllByText('Creative account').length).toBeGreaterThan(0)
  expect(screen.getAllByText('Image to image').length).toBeGreaterThan(0)
})

test.each([
  { admin: false, mobile: false },
  { admin: true, mobile: false },
  { admin: false, mobile: true },
  { admin: true, mobile: true },
])(
  'admin=$admin mobile=$mobile search describes available fields and submits a trimmed keyword on Enter',
  async ({ admin, mobile }) => {
    if (mobile) setMobileViewport()
    const user = userEvent.setup()
    mount(<ImageTaskCenter admin={admin} />)
    await waitFor(() => expect(getImageTasks).toHaveBeenCalled())
    const search = screen.getByRole('textbox', { name: 'Search tasks' })
    expect(search).toHaveAttribute(
      'placeholder',
      admin
        ? 'Task ID, model, specifications or channel name'
        : 'Task ID, model or specifications'
    )
    await user.type(search, '  2K  {Enter}')
    await waitFor(() =>
      expect(vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('q')).toBe(
        '2K'
      )
    )
    expect(vi.mocked(getImageTasks).mock.calls.at(-1)?.[0]).toBe(admin)
    expect(vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('page')).toBe(
      '1'
    )
  }
)

test.each([
  { admin: false, mobile: false },
  { admin: true, mobile: false },
  { admin: false, mobile: true },
  { admin: true, mobile: true },
])(
  'task lists show requested video duration and resolution without substituting output size (admin=$admin mobile=$mobile)',
  async ({ admin, mobile }) => {
    if (mobile) setMobileViewport()
    const video: ImageTask = {
      ...task,
      id: 'video_requested_specifications',
      media_type: 'video',
      model: 'video-model',
      requested_seconds: 8,
      requested_resolution: '720p',
      requested_size: '',
      actual_size: '1920x1080',
    }
    const resolutionOnly: ImageTask = {
      ...video,
      id: 'video_resolution_only',
      requested_seconds: undefined,
      requested_resolution: '',
      requested_size: '1280x720',
    }
    const unavailable: ImageTask = {
      ...resolutionOnly,
      id: 'video_missing_specifications',
      requested_size: '',
    }
    const refunded: ImageTask = {
      ...video,
      id: 'video_refunded_requested_specifications',
      model: 'refunded-video-model',
      status: 'failed',
      billing_status: 'refunded',
      progress: 100,
      finished_at: video.created_at + 10,
      requested_seconds: 15,
      requested_resolution: '1080p',
      actual_size: '',
      can_terminate: false,
    }
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [video, resolutionOnly, unavailable, refunded, task],
      total: 5,
      pages: 1,
      stats: {},
    })
    mount(<ImageTaskCenter admin={admin} />)
    await screen.findByRole('button', { name: video.id })
    for (const [item, expected] of [
      [video, '8s · 720p'],
      [resolutionOnly, '1280x720'],
      [unavailable, '—'],
      [refunded, '15s · 1080p'],
      [task, '2K'],
    ] as const) {
      const container = mobile
        ? screen.getByRole('article', { name: item.id })
        : screen.getByRole('button', { name: item.id }).closest('tr')
      assert(container)
      const modelName = within(container).getByText(item.model, { exact: true })
      expect(modelName).toBeVisible()
      const specifications = mobile
        ? within(container).getByText('Resolution').nextElementSibling
        : modelName.parentElement
      assert(specifications)
      expect(specifications).toHaveTextContent(expected)
      if (item.media_type === 'video') {
        expect(container).not.toHaveTextContent('1920x1080')
        expect(container).not.toHaveTextContent('undefined')
      }
    }
  }
)

test.each([
  { admin: false, scope: 'user' },
  { admin: true, scope: 'administrator' },
])(
  'mobile $scope cards group long model names, cost and actions without desktop column widths',
  async ({ admin }) => {
    setMobileViewport()
    const longModel = `gpt-image-${'extended-model-name-'.repeat(6)}`
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [
        { ...task, model: longModel, billing_status: 'settled', cost: 0.12 },
      ],
      total: 1,
      pages: 1,
      stats: {},
    })
    const user = userEvent.setup()
    mount(<ImageTaskCenter admin={admin} />)
    const card = await screen.findByRole('article', { name: task.id })
    const model = within(card).getByRole('heading', { name: longModel })
    expect(model).toHaveClass('wrap-anywhere')
    expect(
      within(card).getByText('Actual cost').nextElementSibling
    ).toHaveTextContent('$0.12')
    expect(card).not.toHaveTextContent('US$')
    expect(
      within(card).getByRole('progressbar', { name: 'Progress' })
    ).toHaveAttribute('aria-valuenow', '20')
    if (admin) {
      expect(within(card).getByText('Creative account')).toBeVisible()
      expect(within(card).getByText('Sunburst upstream')).toBeVisible()
    } else {
      expect(
        within(card).queryByText('Creative account')
      ).not.toBeInTheDocument()
      expect(
        within(card).queryByText('Sunburst upstream')
      ).not.toBeInTheDocument()
    }
    await user.click(within(card).getByRole('button', { name: 'Copy Task ID' }))
    expect(await navigator.clipboard.readText()).toBe(task.id)
    await user.click(within(card).getByRole('button', { name: 'View' }))
    expect(
      await screen.findByRole('dialog', { name: 'Media task details' })
    ).toBeVisible()
  }
)

test('mobile administrator cards highlight selection and enable the existing batch action', async () => {
  setMobileViewport()
  const user = userEvent.setup()
  mount(<ImageTaskCenter admin />)
  const card = await screen.findByRole('article', { name: task.id })
  const selectedAction = screen.getByRole('button', {
    name: 'Terminate selected',
  })
  expect(
    screen.getByLabelText('Search tasks').closest('.overflow-auto')
  ).toContainElement(selectedAction)
  expect(selectedAction).toBeDisabled()
  await user.click(
    within(card).getByRole('checkbox', { name: `Select task ${task.id}` })
  )
  expect(card.closest('[data-slot=data-table-card]')).toHaveAttribute(
    'data-state',
    'selected'
  )
  expect(selectedAction).toBeEnabled()
  await user.click(
    screen.getByRole('checkbox', { name: 'Select current page' })
  )
  expect(within(card).getByRole('checkbox')).not.toBeChecked()
})

test.each([
  { admin: false, mobile: false },
  { admin: true, mobile: false },
  { admin: false, mobile: true },
  { admin: true, mobile: true },
])(
  'refunded costs show a red strikethrough and settled video costs show green (admin=$admin, mobile=$mobile)',
  async ({ admin, mobile }) => {
    if (mobile) setMobileViewport()
    const refunded = {
      ...task,
      status: 'failed',
      billing_status: 'refunded',
      cost: 0,
      refunded_cost: 0.12,
    }
    const items: ImageTask[] = [
      refunded,
      { ...refunded, id: 'asyncimg_refunded_zero', refunded_cost: 0 },
      {
        ...refunded,
        id: 'asyncimg_refunded_missing',
        refunded_cost: undefined,
      },
      {
        ...refunded,
        id: 'asyncimg_failed_pending',
        billing_status: 'pending',
        cost: 0.23,
      },
      {
        ...task,
        id: 'asyncvideo_settled',
        media_type: 'video',
        status: 'succeeded',
        billing_status: 'settled',
        cost: 0.34,
      },
    ]
    vi.mocked(getImageTasks).mockResolvedValue({
      items,
      total: items.length,
      pages: 1,
      stats: {},
    })
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      task: refunded,
      results: [],
    })
    mount(<ImageTaskCenter admin={admin} />)
    await screen.findByRole('button', { name: refunded.id })
    for (const [id, amount] of [
      [refunded.id, '$0.12'],
      ['asyncimg_refunded_zero', '$0'],
      ['asyncvideo_settled', '$0.34'],
    ]) {
      const container = mobile
        ? screen.getByRole('article', { name: id })
        : screen.getByRole('row', { name: new RegExp(id) })
      const cost = within(container).getByText(amount)
      expect(cost).toBeVisible()
      if (id === 'asyncvideo_settled') {
        expect(cost).toHaveClass('text-emerald-700', 'dark:text-emerald-400')
        expect(cost).not.toHaveClass('text-destructive', 'line-through')
      } else {
        expect(cost).toHaveClass('text-destructive', 'line-through')
      }
    }
    expect(screen.queryByText('$0.23')).not.toBeInTheDocument()
    const unavailable = mobile
      ? screen.getByRole('article', { name: 'asyncimg_refunded_missing' })
      : screen.getByRole('row', { name: /asyncimg_refunded_missing/ })
    expect(within(unavailable).queryByText(/^\$/)).not.toBeInTheDocument()
    const user = userEvent.setup()
    await user.click(screen.getByRole('button', { name: refunded.id }))
    const dialog = await screen.findByRole('dialog', {
      name: 'Media task details',
    })
    const cost = await within(dialog).findByText('$0.12')
    expect(cost).toBeVisible()
    expect(cost).toHaveClass('text-destructive', 'line-through')
  }
)

test('mobile cards distinguish pending charges from a completed free task', async () => {
  setMobileViewport()
  vi.mocked(getImageTasks).mockResolvedValue({
    items: [
      task,
      {
        ...task,
        id: 'asyncimg_free',
        status: 'succeeded',
        billing_status: 'not_billable',
        progress: 100,
      },
    ],
    total: 2,
    pages: 1,
    stats: {},
  })
  mount(<ImageTaskCenter />)
  const pending = await screen.findByRole('article', { name: task.id })
  const free = screen.getByRole('article', { name: 'asyncimg_free' })
  expect(
    within(pending).getByText('Actual cost').nextElementSibling
  ).toHaveTextContent('—')
  expect(
    within(free).getByText('Actual cost').nextElementSibling
  ).toHaveTextContent('$0')
  expect(within(free).getByText('No charge')).toBeVisible()
  expect(within(free).queryByRole('progressbar')).not.toBeInTheDocument()
})

test('mobile tasks with no results retain the shared empty state without selection controls', async () => {
  setMobileViewport()
  vi.mocked(getImageTasks).mockResolvedValue({
    items: [],
    total: 0,
    pages: 0,
    stats: {},
  })
  mount(<ImageTaskCenter admin />)
  expect(await screen.findByText('No image tasks found')).toBeVisible()
  expect(
    screen.getByText('Adjust filters or create an image from the workbench.')
  ).toBeVisible()
  expect(screen.queryByRole('article')).not.toBeInTheDocument()
  expect(screen.queryByRole('checkbox')).not.toBeInTheDocument()
})

test.each([
  { admin: false, scope: 'user' },
  { admin: true, scope: 'administrator' },
])(
  'mobile $scope tasks scroll with their search and statistics',
  async ({ admin }) => {
    setMobileViewport()
    mount(<ImageTaskCenter admin={admin} />)
    const taskLink = await screen.findByRole('button', { name: task.id })
    const pageScroll = screen
      .getByLabelText('Search tasks')
      .closest<HTMLElement>('.overflow-auto')

    expect(pageScroll).toContainElement(
      screen.getByLabelText('Task statistics')
    )
    expect(pageScroll).toContainElement(taskLink)
    expect(
      screen.getByRole('button', { name: 'Go to next page' })
    ).toBeVisible()
  }
)

test.each([
  { admin: false, scope: 'user' },
  { admin: true, scope: 'administrator' },
])(
  'mobile $scope filters apply from the dialog footer and return to page one',
  async ({ admin }) => {
    setMobileViewport()
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [task],
      total: 45,
      pages: 3,
      stats: {},
    })
    const user = userEvent.setup()
    mount(<ImageTaskCenter admin={admin} />)
    await screen.findByRole('button', { name: task.id })
    expect(screen.queryByRole('combobox', { name: 'Status' })).toBeVisible()
    await user.click(screen.getByRole('button', { name: 'Go to next page' }))
    await waitFor(() =>
      expect(vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('page')).toBe(
        '2'
      )
    )
    await user.type(screen.getByLabelText('Search tasks'), 'city')
    await user.click(screen.getByRole('button', { name: /^Date Range:/ }))
    fireEvent.change(screen.getByLabelText('Start date'), {
      target: { value: '2026-10-01' },
    })
    await user.click(screen.getByRole('button', { name: 'Confirm' }))
    await user.click(screen.getByRole('button', { name: 'More filters' }))
    const dialog = await screen.findByRole('dialog', { name: 'More filters' })
    const model = within(dialog).getByLabelText('Model')
    const apply = within(dialog).getByRole('button', { name: 'Apply filters' })
    const fieldsScroll = model.closest<HTMLElement>('.overflow-y-auto')
    expect(fieldsScroll).toContainElement(model)
    expect(fieldsScroll).not.toContainElement(apply)
    expect(within(dialog).getByRole('button', { name: 'Close' })).toBeVisible()
    await user.type(model, 'flare')
    await user.click(
      within(dialog).getByRole('combobox', { name: 'Media type' })
    )
    await user.click(await screen.findByRole('option', { name: 'Video' }))
    expect(
      within(dialog).queryByLabelText('Start date')
    ).not.toBeInTheDocument()
    await user.click(apply)

    await waitFor(() =>
      expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
    )
    await waitFor(() =>
      expect(vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('model')).toBe(
        'flare'
      )
    )
    const request = vi.mocked(getImageTasks).mock.calls.at(-1)
    expect(request?.[0]).toBe(admin)
    expect(request?.[1].get('q')).toBe('city')
    expect(request?.[1].get('media_type')).toBe('video')
    expect(request?.[1].get('start_date')).toBe('2026-10-01')
    expect(request?.[1].get('page')).toBe('1')
    expect(screen.getByRole('button', { name: 'More filters 2' })).toBeVisible()
  }
)

test.each([false, true])(
  'media type filter can select audio tasks (admin=%s)',
  async (admin) => {
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [task],
      total: 1,
      pages: 1,
      stats: {},
    })
    const user = userEvent.setup()
    mount(<ImageTaskCenter admin={admin} />)
    await screen.findByRole('button', { name: task.id })
    await user.click(screen.getByRole('button', { name: 'More filters' }))
    await user.click(screen.getByRole('combobox', { name: 'Media type' }))
    await user.click(screen.getByRole('option', { name: 'Audio' }))
    await user.click(screen.getByRole('button', { name: 'Apply filters' }))
    await waitFor(() =>
      expect(
        vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('media_type')
      ).toBe('audio')
    )
  }
)

test.each([
  { admin: false, scope: 'user' },
  { admin: true, scope: 'administrator' },
])(
  'mobile $scope filters preserve dismissed drafts and reset them when reopened',
  async ({ admin }) => {
    setMobileViewport()
    const user = userEvent.setup()
    mount(<ImageTaskCenter admin={admin} />)
    await screen.findByRole('button', { name: task.id })
    await user.type(screen.getByLabelText('Search tasks'), 'city')
    await user.click(screen.getByRole('button', { name: 'More filters' }))
    const dialog = await screen.findByRole('dialog', { name: 'More filters' })
    await user.type(within(dialog).getByLabelText('Model'), 'flare')
    await user.click(within(dialog).getByRole('button', { name: 'Close' }))
    await waitFor(() =>
      expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
    )
    expect(
      vi.mocked(getImageTasks).mock.calls.at(-1)?.[1].get('model')
    ).toBeNull()
    await user.click(screen.getByRole('button', { name: 'More filters' }))
    const reopened = await screen.findByRole('dialog', { name: 'More filters' })
    expect(within(reopened).getByLabelText('Model')).toHaveValue('flare')
    await user.click(within(reopened).getByRole('button', { name: 'Reset' }))
    expect(within(reopened).getByLabelText('Model')).toHaveValue('')
    await user.keyboard('{Escape}')
    await waitFor(() =>
      expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
    )
    expect(screen.getByLabelText('Search tasks')).toHaveValue('')
    expect(
      screen.getByRole('button', { name: 'Go to next page' })
    ).toBeVisible()
  }
)

test.each([
  { status: 'invoking', media_type: 'image', requiresConfirmation: undefined },
  {
    status: 'execution_unknown',
    media_type: 'image',
    requiresConfirmation: undefined,
  },
  {
    status: 'execution_unknown',
    media_type: 'video',
    requiresConfirmation: undefined,
  },
  { status: 'expired', media_type: 'image', requiresConfirmation: undefined },
  { status: 'expired', media_type: 'video', requiresConfirmation: undefined },
  {
    status: 'execution_unknown',
    media_type: 'image',
    requiresConfirmation: false,
  },
  { status: 'expired', media_type: 'video', requiresConfirmation: true },
  { status: 'failed', media_type: 'image', requiresConfirmation: true },
] as const)(
  'terminates one fixed $media_type $status task after confirmation and retains the dialog when the request fails',
  async ({ status, media_type, requiresConfirmation }) => {
    const user = userEvent.setup()
    const id = media_type === 'video' ? 'video_unknown_execution' : task.id
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [
        {
          ...task,
          id,
          task_id: id,
          status,
          media_type,
          termination_requires_reconciliation: requiresConfirmation,
        },
      ],
      total: 1,
      pages: 1,
      stats: {},
    })
    mount(<ImageTaskCenter admin />)
    let terminationLabel = 'Terminate'
    if (media_type === 'video') {
      terminationLabel = 'End task and refund'
    } else if (status === 'expired') {
      terminationLabel = 'Mark as failed'
    }
    const terminate = (
      await screen.findAllByRole('button', {
        name: terminationLabel,
      })
    )[0]
    await user.click(terminate)
    expect(imageRequest).not.toHaveBeenCalled()
    const confirm = await screen.findByRole('alertdialog', {
      name:
        media_type === 'video'
          ? 'End task and refund'
          : 'Terminate media tasks',
    })
    const needsConfirmation =
      media_type === 'video' ||
      (requiresConfirmation ?? status === 'execution_unknown')
    if (needsConfirmation && media_type !== 'video') {
      expect(confirm).toHaveTextContent(
        'Verify the upstream task before continuing. This stops local processing without cancelling the upstream task and releases any remaining reserved quota.'
      )
    }
    vi.mocked(imageRequest).mockRejectedValueOnce(
      new Error('Termination unavailable')
    )
    const confirmLabel =
      media_type === 'video' ? 'End task and refund' : 'Continue'
    await user.click(
      within(confirm).getByRole('button', { name: confirmLabel })
    )
    await waitFor(() =>
      expect(
        within(confirm).getByRole('button', { name: confirmLabel })
      ).toBeEnabled()
    )
    expect(confirm).toBeInTheDocument()
    vi.mocked(imageRequest).mockResolvedValueOnce({})
    await user.click(
      within(confirm).getByRole('button', { name: confirmLabel })
    )
    await waitFor(() =>
      expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument()
    )
    expect(imageRequest).toHaveBeenLastCalledWith(
      `/api/admin/media-tasks/${id}/terminate`,
      'POST',
      needsConfirmation ? { confirm_upstream_checked: true } : {}
    )
    expect(getImageTasks).toHaveBeenCalledTimes(2)
  }
)

test.each(['single', 'details', 'current page', 'selected'] as const)(
  'quota-unconfirmed failed tasks require both confirmations through %s termination',
  async (action) => {
    const user = userEvent.setup()
    const heldTask = {
      ...task,
      status: 'failed',
      error_code: 'task_age_exceeded',
      billing_status: 'reserved',
      reconciliation_status: 'quota_unconfirmed',
      termination_requires_reconciliation: true,
      termination_requires_quota_reconciliation: true,
    }
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [heldTask],
      total: 1,
      pages: 1,
      stats: {},
    })
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      task: heldTask,
      results: [],
      events: [],
    })
    mount(<ImageTaskCenter admin />)
    await screen.findByRole('button', { name: task.id })
    if (action === 'details') {
      await user.click(screen.getByRole('button', { name: 'View' }))
      const details = await screen.findByRole('dialog', {
        name: 'Media task details',
      })
      await waitFor(() =>
        expect(details).toHaveTextContent(
          'Image quota reservation could not be confirmed'
        )
      )
      await user.click(
        await within(details).findByRole('button', { name: 'Terminate' })
      )
    } else if (action === 'current page') {
      await user.click(
        screen.getByRole('button', { name: 'Terminate current page (1)' })
      )
    } else if (action === 'selected') {
      await user.click(
        screen.getByRole('checkbox', { name: `Select task ${task.id}` })
      )
      await user.click(
        screen.getByRole('button', { name: 'Terminate selected' })
      )
    } else {
      await user.click(screen.getByRole('button', { name: 'Terminate' }))
    }
    const confirmation = await screen.findByRole('alertdialog', {
      name: 'Terminate media tasks',
    })
    expect(confirmation).toHaveTextContent(
      'Verify the upstream task before continuing.'
    )
    expect(confirmation).toHaveTextContent(
      'Ask an administrator to reconcile the quota reservation before trying again.'
    )
    expect(imageRequest).not.toHaveBeenCalled()
    await user.click(
      within(confirmation).getByRole('button', { name: 'Continue' })
    )
    await waitFor(() => expect(imageRequest).toHaveBeenCalledTimes(1))
    expect(imageRequest).toHaveBeenCalledWith(
      `/api/admin/media-tasks/${task.id}/terminate`,
      'POST',
      {
        confirm_upstream_checked: true,
        confirm_quota_reconciled: true,
      }
    )
  }
)

test.each([false, true])(
  'successful tasks keep their success and show file expiry without recovery actions (mobile=%s)',
  async (mobile) => {
    if (mobile) setMobileViewport()
    const completed = {
      ...task,
      status: 'succeeded',
      billing_status: 'settled',
      result_expired: true,
      expires_at: Math.floor(Date.now() / 1000) + 3600,
      can_resume: true,
      can_terminate: true,
      cost: 0.5,
    }
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [completed],
      total: 1,
      pages: 1,
      stats: { succeeded: 1, failed: 0 },
    })
    mount(<ImageTaskCenter admin />)
    await screen.findByRole('checkbox', {
      name: `Select task ${completed.id}`,
    })
    const record = mobile
      ? screen.getByRole('article', { name: completed.id })
      : screen.getByRole('row', { name: new RegExp(completed.id) })
    expect(within(record).getByText('Succeeded')).toBeVisible()
    expect(within(record).getByText('File expired')).toBeVisible()
    expect(within(record).getByText('Settled')).toBeVisible()
    expect(within(record).getByText('$0.5')).toBeVisible()
    expect(
      screen.getByRole('checkbox', { name: `Select task ${completed.id}` })
    ).toHaveAttribute('aria-disabled', 'true')
    expect(screen.queryByRole('button', { name: 'Resume' })).toBeNull()
    expect(screen.queryByRole('button', { name: 'Terminate' })).toBeNull()
    expect(
      screen.getByRole('button', { name: 'Terminate selected' })
    ).toBeDisabled()
    expect(imageRequest).not.toHaveBeenCalled()
  }
)

test.each(['image', 'video'] as const)(
  'successful %s task details do not offer an expired file as a playable or downloadable result',
  async (mediaType) => {
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      task: {
        ...task,
        media_type: mediaType,
        status: 'succeeded',
        billing_status: 'settled',
        result_expired: true,
        expires_at: Math.floor(Date.now() / 1000) + 3600,
        can_resume: true,
        can_terminate: true,
        cost: 0.5,
      },
      results: [{ ...detail.results[0], authenticated: true }],
    } as ImageTaskDetail)
    const manage = vi.fn()
    mount(
      <ImageTaskDetails
        id={task.id}
        admin
        userId={101}
        canManage
        onClose={vi.fn()}
        onManage={manage}
      />
    )
    const dialog = await screen.findByRole('dialog', {
      name: 'Media task details',
    })
    expect(await within(dialog).findByText('Succeeded')).toBeVisible()
    expect(within(dialog).getAllByText('File expired')).toHaveLength(2)
    expect(within(dialog).getByText('$0.5')).toBeVisible()
    expect(within(dialog).queryByRole('button', { name: 'Resume' })).toBeNull()
    expect(
      within(dialog).queryByRole('button', { name: 'Terminate' })
    ).toBeNull()
    expect(
      within(dialog).queryByRole('button', { name: 'Download image' })
    ).toBeNull()
    expect(within(dialog).queryByText('Download')).toBeNull()
    expect(
      within(dialog).queryByRole('button', { name: 'Refresh link' })
    ).toBeNull()
    expect(within(dialog).queryByAltText('Generated image')).toBeNull()
    expect(dialog.querySelector('video')).toBeNull()
    expect(imageBlob).not.toHaveBeenCalled()
    expect(authenticatedMediaBlob).not.toHaveBeenCalled()
    expect(manage).not.toHaveBeenCalled()
  }
)

test.each(['image', 'video'] as const)(
  'open successful %s details remove cached file actions when retention expires without another task response',
  async (mediaType) => {
    vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout'] })
    const expiresAt = Math.floor(Date.now() / 1000) + 2
    const link = 'https://example.com/completed-video.mp4'
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      task: {
        ...task,
        media_type: mediaType,
        status: 'succeeded',
        billing_status: 'settled',
        result_expired: false,
        expires_at: expiresAt,
        can_resume: true,
        can_terminate: true,
        cost: 0.5,
      },
      results: [{ ...detail.results[0], url: link, view_url: link }],
    })
    const view = mount(
      <ImageTaskDetails
        id={task.id}
        admin
        userId={101}
        canManage
        onClose={vi.fn()}
        onManage={vi.fn()}
      />
    )
    try {
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0)
      })
      const dialog = screen.getByRole('dialog', { name: 'Media task details' })
      if (mediaType === 'video') {
        expect(dialog.querySelector('video')).toHaveAttribute('src', link)
      } else {
        await act(async () => {
          await vi.advanceTimersByTimeAsync(1)
        })
        expect(within(dialog).getByAltText('Generated image')).toHaveAttribute(
          'src',
          link
        )
      }
      const requestCount = vi.mocked(getImageTask).mock.calls.length
      await act(async () => {
        await vi.advanceTimersByTimeAsync(3000)
      })
      expect(within(dialog).getByText('Succeeded')).toBeVisible()
      expect(within(dialog).getAllByText('File expired')).toHaveLength(2)
      expect(within(dialog).getByText('$0.5')).toBeVisible()
      expect(dialog.querySelector('video')).toBeNull()
      expect(within(dialog).queryByAltText('Generated image')).toBeNull()
      expect(within(dialog).queryByText('Download')).toBeNull()
      expect(
        within(dialog).queryByRole('button', { name: 'Resume' })
      ).toBeNull()
      expect(
        within(dialog).queryByRole('button', { name: 'Terminate' })
      ).toBeNull()
      expect(getImageTask).toHaveBeenCalledTimes(requestCount)
      expect(imageRequest).not.toHaveBeenCalled()
    } finally {
      await act(async () => {
        view.unmount()
        // Base UI batches rAF callbacks across components. Flush its queued
        // unmount frame before restoring timers so later dialogs can close.
        await vi.runOnlyPendingTimersAsync()
      })
      vi.useRealTimers()
    }
  }
)

test.each([false, true])(
  'a successful task reaching file expiry updates its badge and clears actionable selection without polling (mobile=%s)',
  async (mobile) => {
    if (mobile) setMobileViewport()
    vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout'] })
    const completed = {
      ...task,
      status: 'succeeded',
      billing_status: 'settled',
      result_expired: false,
      expires_at: Math.floor(Date.now() / 1000) + 2,
      can_resume: true,
      can_terminate: true,
    }
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [completed],
      total: 1,
      pages: 1,
      stats: {},
    })
    const view = mount(<ImageTaskCenter admin />)
    try {
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0)
      })
      const checkbox = screen.getByRole('checkbox', {
        name: `Select task ${completed.id}`,
      })
      expect(checkbox).not.toHaveAttribute('aria-disabled', 'true')
      fireEvent.click(checkbox)
      expect(checkbox).toBeChecked()
      await act(async () => {
        await vi.advanceTimersByTimeAsync(3000)
      })
      const record = mobile
        ? screen.getByRole('article', { name: completed.id })
        : screen.getByRole('row', { name: new RegExp(completed.id) })
      expect(within(record).getByText('Succeeded')).toBeVisible()
      expect(within(record).getByText('File expired')).toBeVisible()
      const expiredCheckbox = screen.getByRole('checkbox', {
        name: `Select task ${completed.id}`,
      })
      expect(expiredCheckbox).toHaveAttribute('aria-disabled', 'true')
      expect(expiredCheckbox).not.toBeChecked()
      expect(
        screen.getByRole('button', { name: 'Terminate selected' })
      ).toBeDisabled()
      expect(screen.queryByRole('button', { name: 'Resume' })).toBeNull()
      expect(screen.queryByRole('button', { name: 'Terminate' })).toBeNull()
      expect(getImageTasks).toHaveBeenCalledTimes(1)
      expect(imageRequest).not.toHaveBeenCalled()
    } finally {
      await act(async () => {
        view.unmount()
        await vi.runOnlyPendingTimersAsync()
      })
      vi.useRealTimers()
    }
  }
)

test('a 90-day file retention deadline survives browser timeout limits without polling task data', async () => {
  vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout'] })
  vi.mocked(getImageTasks).mockResolvedValue({
    items: [
      {
        ...task,
        status: 'succeeded',
        result_expired: false,
        expires_at: Math.floor(Date.now() / 1000) + 90 * 86400,
        can_terminate: false,
      },
    ],
    total: 1,
    pages: 1,
    stats: {},
  })
  const view = mount(<ImageTaskCenter />)
  try {
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0)
    })
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30 * 86400000)
    })
    expect(screen.queryByText('File expired')).toBeNull()
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30 * 86400000)
    })
    expect(screen.queryByText('File expired')).toBeNull()
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30 * 86400000)
    })
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1)
    })
    expect(screen.getByText('File expired')).toBeVisible()
    expect(getImageTasks).toHaveBeenCalledTimes(1)
    expect(imageRequest).not.toHaveBeenCalled()
  } finally {
    await act(async () => {
      view.unmount()
      await vi.runOnlyPendingTimersAsync()
    })
    vi.useRealTimers()
  }
})

test.each([
  {
    mobile: false,
    status: 'succeeded',
    billing_status: 'settled',
    result_expired: false,
    can_terminate: true,
  },
  {
    mobile: true,
    status: 'succeeded',
    billing_status: 'unknown',
    result_expired: true,
    can_terminate: true,
  },
  {
    mobile: false,
    status: 'failed',
    billing_status: 'refunded',
    result_expired: false,
    can_terminate: true,
  },
  {
    mobile: true,
    status: 'failed',
    billing_status: 'not_billable',
    result_expired: false,
    can_terminate: true,
  },
  {
    mobile: false,
    status: 'uploading',
    billing_status: 'reserved',
    result_expired: false,
    can_terminate: false,
  },
  {
    mobile: true,
    status: 'upstream_succeeded',
    billing_status: 'reserved',
    result_expired: false,
    can_terminate: false,
  },
])(
  'completed or server-protected $status/$billing_status videos have no termination actions or batch selection (mobile=$mobile)',
  async ({ mobile, status, billing_status, result_expired, can_terminate }) => {
    if (mobile) setMobileViewport()
    const user = userEvent.setup()
    const expired = {
      ...task,
      id: 'video_expired_unsuccessful',
      task_id: 'video_expired_unsuccessful',
      media_type: 'video' as const,
      status: 'expired',
      billing_status: 'reserved',
      can_terminate: true,
    }
    const completed = {
      ...expired,
      id: 'video_completed_or_protected',
      task_id: 'video_completed_or_protected',
      status,
      result_expired,
      billing_status,
      can_terminate,
    }
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [expired, completed],
      total: 2,
      pages: 1,
      stats: {},
    })
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      task: completed,
      results: [],
    })
    mount(<ImageTaskCenter admin />)
    expect(
      await screen.findByRole('checkbox', {
        name: `Select task ${expired.id}`,
      })
    ).not.toHaveAttribute('aria-disabled', 'true')
    expect(
      screen.getByRole('checkbox', {
        name: `Select task ${completed.id}`,
      })
    ).toHaveAttribute('aria-disabled', 'true')
    expect(
      screen.getAllByRole('button', { name: 'End task and refund' })
    ).toHaveLength(1)
    expect(
      screen.getByRole('button', { name: 'Terminate current page (1)' })
    ).toBeEnabled()
    await user.click(screen.getByRole('button', { name: completed.id }))
    const details = await screen.findByRole('dialog', {
      name: 'Media task details',
    })
    expect(
      within(details).queryByRole('button', { name: 'End task and refund' })
    ).not.toBeInTheDocument()
    await user.click(within(details).getByRole('button', { name: 'Close' }))
    await waitFor(() =>
      expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
    )
    await user.click(
      screen.getByRole('checkbox', { name: 'Select current page' })
    )
    expect(
      screen.getByRole('checkbox', {
        name: `Select task ${completed.id}`,
      })
    ).not.toBeChecked()
    await user.click(screen.getByRole('button', { name: 'Terminate selected' }))
    const confirmation = await screen.findByRole('alertdialog', {
      name: 'Terminate media tasks',
    })
    await user.click(
      within(confirmation).getByRole('button', { name: 'Continue' })
    )
    await waitFor(() => expect(imageRequest).toHaveBeenCalledTimes(1))
    expect(imageRequest).toHaveBeenCalledWith(
      `/api/admin/media-tasks/${expired.id}/terminate`,
      'POST',
      { confirm_upstream_checked: true }
    )
  }
)

test.each([
  {
    status: 'execution_unknown',
    requiresConfirmation: undefined,
  },
  { status: 'expired', requiresConfirmation: true },
  {
    status: 'execution_unknown',
    requiresConfirmation: false,
  },
])(
  'video $status details always request explicit termination confirmation (server flag=$requiresConfirmation)',
  async ({ status, requiresConfirmation }) => {
    const onManage = vi.fn()
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      task: {
        ...task,
        media_type: 'video',
        status,
        termination_requires_reconciliation: requiresConfirmation,
      },
      results: [],
    })
    mount(
      <ImageTaskDetails
        id={task.id}
        admin
        userId={101}
        canManage
        onClose={vi.fn()}
        onManage={onManage}
      />
    )
    const user = userEvent.setup()
    await user.click(
      await screen.findByRole('button', {
        name: 'End task and refund',
      })
    )
    expect(onManage).toHaveBeenCalledWith('terminate', true, undefined, true)
  }
)

test('a selected task that becomes successful on refresh is excluded from termination', async () => {
  const user = userEvent.setup()
  mount(<ImageTaskCenter admin />)
  await user.click(
    await screen.findByRole('checkbox', { name: `Select task ${task.id}` })
  )
  expect(
    screen.getByRole('button', { name: 'Terminate selected' })
  ).toBeEnabled()
  vi.mocked(getImageTasks).mockResolvedValue({
    items: [{ ...task, status: 'succeeded', can_terminate: false }],
    total: 1,
    pages: 1,
    stats: {},
  })
  await user.click(screen.getByRole('button', { name: 'Refresh' }))
  await waitFor(() =>
    expect(
      screen.getByRole('button', { name: 'Terminate selected' })
    ).toBeDisabled()
  )
  expect(
    screen.getByRole('button', { name: 'Terminate current page (0)' })
  ).toBeDisabled()
  expect(
    screen.getByRole('checkbox', { name: `Select task ${task.id}` })
  ).not.toBeChecked()
  expect(imageRequest).not.toHaveBeenCalled()
})

test.each([
  { admin: false, mobile: false, refunded: false },
  { admin: true, mobile: false, refunded: false },
  { admin: false, mobile: true, refunded: false },
  { admin: true, mobile: false, refunded: true },
])(
  'video details show requested duration and resolution before reference links and open original parameters on demand (admin=$admin mobile=$mobile refunded=$refunded)',
  async ({ admin, mobile, refunded }) => {
    if (mobile) setMobileViewport()
    const parameters = {
      model: 'video-model',
      prompt: 'Continue the camera movement from the reference clip',
      seconds: 8,
      seed: 0,
      generate_audio: false,
    }
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      task: {
        ...task,
        media_type: 'video',
        model: parameters.model,
        ...(refunded && {
          status: 'failed',
          billing_status: 'refunded',
          progress: 100,
          finished_at: task.created_at + 10,
          can_terminate: false,
        }),
        requested_seconds: 8,
        requested_resolution: '720p',
        actual_size: refunded ? '' : '1920x1080',
        request_parameters: parameters,
        reference_media: [
          { type: 'image', url: 'https://example.com/first-frame.png' },
          { type: 'video', url: 'https://example.com/source.mp4' },
          { type: 'audio', url: 'https://example.com/voice.mp3' },
        ],
      },
      results: [],
    })
    mount(
      <ImageTaskDetails
        id={task.id}
        admin={admin}
        userId={101}
        canManage={false}
        onClose={vi.fn()}
        onManage={vi.fn()}
      />
    )
    const user = userEvent.setup()
    const details = await screen.findByRole('dialog', {
      name: 'Media task details',
    })
    expect(await within(details).findByText('Requested duration')).toBeVisible()
    expect(
      within(details).getByText(parameters.model, { exact: true })
    ).toBeVisible()
    const requestedSpecifications = within(details)
      .getByText('Requested duration')
      .closest('dl')
    assert(requestedSpecifications)
    expect(within(requestedSpecifications).getByText('8s')).toBeVisible()
    expect(
      within(requestedSpecifications).getByText('Resolution').nextElementSibling
    ).toHaveTextContent('720p')
    expect(requestedSpecifications).toHaveTextContent(/8s.*Resolution.*720p/)
    expect(requestedSpecifications).not.toHaveTextContent('1920x1080')
    expect(within(details).getByText('Time spent')).toBeVisible()
    for (const reference of [
      {
        label: 'Reference image 1',
        url: 'https://example.com/first-frame.png',
      },
      { label: 'Reference video 2', url: 'https://example.com/source.mp4' },
      { label: 'Reference audio 3', url: 'https://example.com/voice.mp3' },
    ]) {
      expect(
        within(details).getByRole('button', {
          name: `Copy URL · ${reference.label}`,
        })
      ).toHaveTextContent(reference.url)
    }
    expect(details.querySelector('img, video, audio')).toBeNull()
    expect(imageRequest).not.toHaveBeenCalled()
    expect(screen.queryByLabelText('Original request parameters')).toBeNull()
    const trigger = within(details).getByRole('button', {
      name: 'View request parameters',
    })
    expect(trigger).toBeEnabled()
    await user.click(trigger)
    const parametersDialog = await screen.findByRole('dialog', {
      name: 'Original request parameters',
    })
    expect(
      within(parametersDialog).getByLabelText('Original request parameters')
    ).toHaveTextContent('"generate_audio": false')
    expect(
      within(parametersDialog).getByLabelText('Original request parameters')
    ).toHaveTextContent('"seed": 0')
    await user.click(
      within(parametersDialog).getByRole('button', {
        name: 'Copy request parameters',
      })
    )
    expect(await navigator.clipboard.readText()).toBe(
      JSON.stringify(parameters, null, 2)
    )
    await user.keyboard('{Escape}')
    await waitFor(() =>
      expect(
        screen.queryByRole('dialog', { name: 'Original request parameters' })
      ).not.toBeInTheDocument()
    )
    expect(details).toBeVisible()
    await user.click(
      within(details).getByRole('button', {
        name: 'Copy all reference media URLs',
      })
    )
    expect(await navigator.clipboard.readText()).toBe(
      'https://example.com/first-frame.png\nhttps://example.com/source.mp4\nhttps://example.com/voice.mp3'
    )
  }
)

test('video details leave missing historical request data unavailable', async () => {
  vi.mocked(getImageTask).mockResolvedValue({
    ...detail,
    task: { ...task, media_type: 'video' },
    results: [],
  })
  mount(
    <ImageTaskDetails
      id={task.id}
      admin
      userId={101}
      canManage={false}
      onClose={vi.fn()}
      onManage={vi.fn()}
    />
  )
  expect(await screen.findByText('Requested duration')).toBeVisible()
  expect(
    screen.getByRole('button', { name: 'View request parameters' })
  ).toBeDisabled()
  expect(
    screen.getByText(
      'Original request parameters are unavailable for this task.'
    )
  ).toBeVisible()
  expect(screen.queryByText('Reference media')).not.toBeInTheDocument()
  expect(
    screen.queryByRole('dialog', { name: 'Original request parameters' })
  ).not.toBeInTheDocument()
})

test('video details explain when no stage history was recorded', async () => {
  vi.mocked(getImageTask).mockResolvedValue({
    task: {
      ...task,
      media_type: 'video',
      attempt_history: undefined,
      attempt_history_unavailable: true,
      reconciliation_status: 'upstream_unconfirmed',
    },
    results: [],
    events: [],
  })
  mount(
    <ImageTaskDetails
      id={task.id}
      admin
      userId={101}
      canManage={false}
      onClose={vi.fn()}
      onManage={vi.fn()}
    />
  )
  expect(await screen.findByText('No history data available')).toBeVisible()
  expect(
    screen.getByText('Attempt history is unavailable for this task.')
  ).toBeVisible()
  expect(
    screen.getAllByText('Upstream execution could not be confirmed')
  ).toHaveLength(2)
  expect(screen.queryByRole('list')).not.toBeInTheDocument()
})

test.each([
  {
    status: 'accepted',
    label: 'Upstream task already accepted',
    keyIndex: null,
  },
  {
    status: 'execution_unknown',
    label: 'Execution unknown',
    keyIndex: undefined,
  },
  { status: 'failed', label: 'Failed', keyIndex: 0 },
  { status: 'succeeded', label: 'Succeeded', keyIndex: 2 },
] as const)(
  'video attempt $status retains its explicit outcome and known account slot',
  async ({ status, label, keyIndex }) => {
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      task: {
        ...task,
        media_type: 'video',
        reconciliation_status: 'resolved',
        attempt_history: [
          {
            channel_name: 'Current video upstream',
            key_index: keyIndex,
            started_at: 1789600001,
            finished_at: 1789600009,
            dispatched: true,
            reference_mode: 'remote',
            error_code: 0,
            status,
          },
        ],
      },
      results: [],
    })
    mount(
      <ImageTaskDetails
        id={task.id}
        admin
        userId={101}
        canManage={false}
        onClose={vi.fn()}
        onManage={vi.fn()}
      />
    )
    const user = userEvent.setup()
    await user.click(
      await screen.findByRole('button', { name: 'Attempt history (1)' })
    )
    const row = screen.getByRole('row', { name: /Current video upstream/ })
    expect(within(row).getByText(label)).toBeVisible()
    if (keyIndex == null) {
      expect(within(row).getByText('Unknown')).toBeVisible()
      expect(within(row).queryByText(/Account slot/)).not.toBeInTheDocument()
    } else {
      expect(
        within(row).getByText(`Account slot ${keyIndex + 1}`)
      ).toBeVisible()
    }
    if (status !== 'succeeded') {
      expect(within(row).queryByText('Succeeded')).not.toBeInTheDocument()
    }
  }
)

test('admin attempt history shows each local original-image download outcome', async () => {
  vi.mocked(getImageTask).mockResolvedValue({
    ...detail,
    task: {
      ...task,
      request_type: 'upscale',
      attempt_history: [
        {
          channel_name: 'Upscale upstream',
          started_at: 1789600001,
          finished_at: 1789600009,
          reference_mode: 'passthrough_fallback_local',
          dispatched: true,
          error_code: 0,
          local_reference_attempts: [
            {
              started_at: 1789600002,
              finished_at: 1789600003,
              outcome: 'failed',
              error_message: 'image reference returned HTTP 503',
            },
            {
              started_at: 1789600004,
              finished_at: 1789600005,
              outcome: 'failed',
              error_message: 'image reference download timed out',
            },
            {
              started_at: 1789600006,
              finished_at: 1789600007,
              outcome: 'succeeded',
            },
          ],
        },
      ],
    },
    results: [],
    events: [
      {
        id: 1,
        event_type: 'upscale_local_download_failed',
        status: 'invoking',
        message: '',
        created_at: 1789600003,
      },
      {
        id: 2,
        event_type: 'upscale_local_download_succeeded',
        status: 'invoking',
        message: '',
        created_at: 1789600007,
      },
    ],
  })
  mount(
    <ImageTaskDetails
      id={task.id}
      admin
      userId={101}
      canManage={false}
      onClose={vi.fn()}
      onManage={vi.fn()}
    />
  )

  const user = userEvent.setup()
  await user.click(
    await screen.findByRole('button', { name: 'Attempt history (1)' })
  )
  const row = within(screen.getByRole('row', { name: /Upscale upstream/ }))
  const attempts = row.getAllByRole('listitem')
  expect(attempts).toHaveLength(3)
  expect(attempts[0]).toHaveTextContent('Local download attempt 1')
  expect(attempts[0]).toHaveTextContent('image reference returned HTTP 503')
  expect(attempts[1]).toHaveTextContent('Local download attempt 2')
  expect(attempts[1]).toHaveTextContent('image reference download timed out')
  expect(attempts[2]).toHaveTextContent('Local download attempt 3')
  expect(attempts[2]).toHaveTextContent('Succeeded')
  expect(screen.getByText('Local original image download failed')).toBeVisible()
  expect(screen.getByText('Reference media ready')).toBeVisible()
})

test.each([false, true])(
  'video stage history is translated and keeps routing diagnostics administrator-only (admin=%s)',
  async (admin) => {
    vi.mocked(getImageTask).mockResolvedValue({
      task: { ...task, media_type: 'video' },
      results: [],
      events: [
        {
          id: 1,
          event_type: 'reference_ready',
          status: 'processing',
          message: 'private-video-audit-diagnostic',
          created_at: 1789600001,
        },
        {
          id: 2,
          event_type: 'submitted',
          status: 'processing',
          message: '',
          created_at: 1789600002,
        },
        {
          id: 3,
          event_type: 'billing_unknown',
          status: 'execution_unknown',
          message: '',
          created_at: 1789600003,
        },
      ],
    })
    mount(
      <ImageTaskDetails
        id={task.id}
        admin={admin}
        userId={101}
        canManage={false}
        onClose={vi.fn()}
        onManage={vi.fn()}
      />
    )
    expect(await screen.findByText('Reference media ready')).toBeVisible()
    expect(screen.getByText('Upstream task already accepted')).toBeVisible()
    expect(screen.getByText('Billing status unknown')).toBeVisible()
    if (admin) {
      expect(screen.getByText('private-video-audit-diagnostic')).toBeVisible()
      expect(
        screen.getByText('Account attempts and reconciliation')
      ).toBeVisible()
    } else {
      expect(
        screen.queryByText('private-video-audit-diagnostic')
      ).not.toBeInTheDocument()
      expect(
        screen.queryByText('Account attempts and reconciliation')
      ).not.toBeInTheDocument()
      expect(screen.queryByText('Previous upstream')).not.toBeInTheDocument()
    }
  }
)

test('admin details show named attempts and generated images without rendering raw fingerprints', async () => {
  const user = userEvent.setup()
  mount(
    <ImageTaskDetails
      id={task.id}
      admin
      userId={101}
      canManage
      onClose={vi.fn()}
      onManage={vi.fn()}
    />
  )
  await screen.findByText('Studio key')
  await user.click(screen.getByRole('button', { name: /Attempt history/ }))
  expect(await screen.findByText('Previous upstream')).toBeVisible()
  expect(screen.getByText('Account slot 3')).toBeVisible()
  expect(screen.getByText('HTTP status: 503')).toBeVisible()
  expect(
    screen.getByText('Upstream image service temporarily unavailable')
  ).toBeVisible()
  expect(screen.getByText('Studio key')).toBeVisible()
  expect(
    screen.queryByText('secret-fingerprint-canary')
  ).not.toBeInTheDocument()
  expect(
    screen.getByRole('button', { name: /Copy URL.*Reference image 1/ })
  ).toHaveTextContent('https://example.com/reference.png')
  expect(
    screen.getByRole('button', { name: /Copy URL.*Reference image 2/ })
  ).toHaveTextContent('https://example.com/reference-2.png')
  expect(screen.getByText(/Embedded image/)).toBeVisible()
  expect(
    screen.getByRole('button', { name: 'Copy all reference image URLs' })
  ).toBeVisible()
  expect(
    screen.getByRole('button', { name: /Open in new tab.*Reference image 1/ })
  ).toBeVisible()
  expect(
    screen.queryByRole('img', { name: /reference/i })
  ).not.toBeInTheDocument()
  expect(
    screen.getByText(
      'Click the URL to copy it. Use the button on the right to open the reference image in a new tab.'
    )
  ).toBeVisible()
  const openWindow = vi.spyOn(window, 'open').mockImplementation(() => null)
  await user.click(
    screen.getByRole('button', { name: 'Copy all reference image URLs' })
  )
  expect(await navigator.clipboard.readText()).toBe(
    'https://example.com/reference.png\nhttps://example.com/reference-2.png'
  )
  await user.click(
    screen.getByRole('button', { name: /Copy URL.*Reference image 1/ })
  )
  expect(await navigator.clipboard.readText()).toBe(
    'https://example.com/reference.png'
  )
  await user.click(
    screen.getByRole('button', { name: /Open in new tab.*Reference image 1/ })
  )
  expect(openWindow).toHaveBeenCalledWith(
    'https://example.com/reference.png',
    '_blank',
    'noopener,noreferrer'
  )
  openWindow.mockRestore()
  await user.click(
    await screen.findByRole('button', { name: 'Image Preview: 1' })
  )
  const preview = await screen.findByRole('dialog', { name: 'Image Preview' })
  const image = within(preview).getByAltText('Generated image')
  expect(image).toHaveAttribute('src', 'https://example.com/result.png')
  expect(imageRequest).not.toHaveBeenCalled()
  fireEvent.error(image)
  expect(within(preview).getByText('Failed to load image')).toBeVisible()
  fireEvent.load(image)
  expect(
    within(preview).queryByText('Failed to load image')
  ).not.toBeInTheDocument()
  await user.keyboard('{Escape}')
  await waitFor(() =>
    expect(
      screen.queryByRole('dialog', { name: 'Image Preview' })
    ).not.toBeInTheDocument()
  )
  expect(
    screen.getByRole('dialog', { name: 'Media task details' })
  ).toBeVisible()
})

test.each([
  { videoOnly: false, mobile: false },
  { videoOnly: true, mobile: false },
  { videoOnly: true, mobile: true },
])(
  'batch termination confirms upstream verification when videoOnly=$videoOnly mobile=$mobile',
  async ({ videoOnly, mobile }) => {
    if (mobile) setMobileViewport()
    const user = userEvent.setup()
    const id = videoOnly ? 'video_unknown_execution' : 'asyncimg_unknown'
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [
        { ...task, can_terminate: !videoOnly },
        {
          ...task,
          id,
          task_id: id,
          media_type: videoOnly ? 'video' : 'image',
          status: 'execution_unknown',
        },
      ],
      total: 2,
      pages: 1,
      stats: {},
    })
    mount(<ImageTaskCenter admin />)
    await user.click(
      await screen.findByRole('button', {
        name: `Terminate current page (${videoOnly ? 1 : 2})`,
      })
    )
    const confirmation = await screen.findByRole('alertdialog', {
      name: 'Terminate media tasks',
    })
    expect(confirmation).toHaveTextContent(
      'Verify the upstream task before continuing.'
    )
    expect(confirmation).toHaveTextContent(
      videoOnly
        ? 'refunds its remaining charge'
        : 'releases any remaining reserved quota'
    )
    expect(imageRequest).not.toHaveBeenCalled()
    vi.mocked(imageRequest).mockResolvedValue({})
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [
        { ...task, id, task_id: id, status: 'failed', can_terminate: false },
      ],
      total: 1,
      pages: 1,
      stats: {},
    })

    await user.click(
      within(confirmation).getByRole('button', { name: 'Continue' })
    )

    await waitFor(() =>
      expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument()
    )
    expect(imageRequest).toHaveBeenCalledWith(
      `/api/admin/media-tasks/${id}/terminate`,
      'POST',
      { confirm_upstream_checked: true }
    )
    expect(
      await screen.findByRole('button', { name: 'Terminate current page (0)' })
    ).toBeDisabled()
    expect(
      screen.queryByRole('button', { name: 'Terminate' })
    ).not.toBeInTheDocument()
  }
)

test('batch termination of twelve fixed tasks refills three request slots, reports progress and retains failures in task order', async () => {
  const user = userEvent.setup()
  const items = Array.from({ length: 12 }, (_, index) => ({
    ...task,
    id: `asyncimg_batch_${index}`,
    task_id: `asyncimg_batch_${index}`,
  }))
  vi.mocked(getImageTasks).mockResolvedValue({
    items,
    total: items.length,
    pages: 1,
    stats: {},
  })
  const requests: {
    resolve: (value: unknown) => void
    reject: (error: Error) => void
  }[] = []
  vi.mocked(imageRequest).mockImplementation(
    () => new Promise((resolve, reject) => requests.push({ resolve, reject }))
  )
  mount(
    <>
      <ImageTaskCenter admin />
      <Toaster />
    </>
  )
  await user.click(
    await screen.findByRole('button', { name: 'Terminate current page (12)' })
  )
  const confirmation = await screen.findByRole('alertdialog', {
    name: 'Terminate media tasks',
  })
  const confirm = within(confirmation).getByRole('button', { name: 'Continue' })
  await user.click(confirm)
  await waitFor(() => expect(imageRequest).toHaveBeenCalledTimes(3))
  expect(within(confirmation).getByRole('status')).toHaveTextContent(
    '0/12 completed'
  )
  expect(confirm).toBeDisabled()
  expect(
    within(confirmation).getByRole('button', { name: 'Cancel' })
  ).toBeDisabled()
  await user.click(confirm)
  expect(imageRequest).toHaveBeenCalledTimes(3)

  const client = clients.at(-1)
  assert(client)
  act(() => {
    client.setQueriesData(
      { queryKey: ['image-task-center'] },
      { items: [task], total: 1, pages: 1, stats: {} }
    )
  })
  await act(async () => requests[2].reject(new Error('Third task failed')))
  await waitFor(() => expect(imageRequest).toHaveBeenCalledTimes(4))
  expect(within(confirmation).getByRole('status')).toHaveTextContent(
    '1/12 completed'
  )
  await act(async () => requests[0].reject(new Error('First task failed')))
  await waitFor(() => expect(imageRequest).toHaveBeenCalledTimes(5))
  for (let index = 3; index < items.length; index += 1) {
    await act(async () => requests[index].resolve({}))
    await waitFor(() =>
      expect(imageRequest).toHaveBeenCalledTimes(Math.min(12, index + 3))
    )
  }
  expect(within(confirmation).getByRole('status')).toHaveTextContent(
    '11/12 completed'
  )
  expect(confirm).toBeDisabled()
  expect(getImageTasks).toHaveBeenCalledTimes(1)
  expect(vi.mocked(imageRequest).mock.calls).toEqual(
    items.map((item) => [
      `/api/admin/media-tasks/${item.id}/terminate`,
      'POST',
      undefined,
    ])
  )
  await act(async () => requests[1].resolve({}))
  await waitFor(() =>
    expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument()
  )
  expect(
    await screen.findByText('Task termination: 10 succeeded, 2 failed')
  ).toBeVisible()
  const failures = screen
    .getByText('asyncimg_batch_0: First task failed')
    .closest('ul')
  assert(failures)
  expect(
    within(failures)
      .getAllByRole('listitem')
      .map((item) => item.textContent)
  ).toEqual([
    'asyncimg_batch_0: First task failed',
    'asyncimg_batch_2: Third task failed',
  ])
  expect(imageRequest).toHaveBeenCalledTimes(12)

  await user.click(
    screen.getByRole('button', { name: 'Terminate current page (12)' })
  )
  const nextConfirmation = await screen.findByRole('alertdialog')
  await user.click(
    within(nextConfirmation).getByRole('button', { name: 'Continue' })
  )
  await waitFor(() => expect(imageRequest).toHaveBeenCalledTimes(15))
  expect(within(nextConfirmation).getByRole('status')).toHaveTextContent(
    '0/12 completed'
  )
  await act(async () => {
    for (const request of requests.slice(12)) {
      request.resolve({})
    }
  })
  for (let index = 15; index < 24; index += 3) {
    await waitFor(() => expect(imageRequest).toHaveBeenCalledTimes(index + 3))
    await act(async () => {
      for (const request of requests.slice(index, index + 3)) {
        request.resolve({})
      }
    })
  }
  await waitFor(() =>
    expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument()
  )
})

test('batch termination pauses automatic list polling until completion and then resumes it', async () => {
  let finish!: (value: unknown) => void
  vi.mocked(imageRequest).mockReturnValueOnce(
    new Promise((resolve) => {
      finish = resolve
    })
  )
  mount(<ImageTaskCenter admin />)
  await screen.findByRole('button', { name: task.id })
  vi.useFakeTimers({ toFake: ['Date', 'setInterval', 'clearInterval'] })
  try {
    fireEvent.click(screen.getByRole('button', { name: 'Auto refresh' }))
    fireEvent.click(
      screen.getByRole('button', { name: 'Terminate current page (1)' })
    )
    const confirmation = await screen.findByRole('alertdialog')
    fireEvent.click(
      within(confirmation).getByRole('button', { name: 'Continue' })
    )
    await waitFor(() => expect(imageRequest).toHaveBeenCalledTimes(1))
    await act(async () => {
      await vi.advanceTimersByTimeAsync(11_000)
    })
    expect(getImageTasks).toHaveBeenCalledTimes(1)
    expect(
      within(confirmation).getByRole('button', { name: 'Continue' })
    ).toBeDisabled()
    await act(async () => finish({}))
    await waitFor(() =>
      expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument()
    )
    expect(getImageTasks).toHaveBeenCalledTimes(2)
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000)
    })
    await waitFor(() => expect(getImageTasks).toHaveBeenCalledTimes(3))
  } finally {
    vi.useRealTimers()
  }
})

test.each([
  { failure: false, dismiss: false },
  { failure: true, dismiss: false },
  { failure: true, dismiss: true },
])(
  'batch termination failure=$failure dismiss=$dismiss shows a transient summary and retains failure details',
  async ({ failure, dismiss }) => {
    const user = userEvent.setup()
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [
        task,
        { ...task, id: 'asyncimg_second', task_id: 'asyncimg_second' },
      ],
      total: 2,
      pages: 1,
      stats: {},
    })
    vi.mocked(imageRequest).mockResolvedValueOnce({})
    if (failure) {
      vi.mocked(imageRequest).mockRejectedValueOnce(
        new Error('Termination unavailable')
      )
    } else {
      vi.mocked(imageRequest).mockResolvedValueOnce({})
    }
    mount(
      <>
        <ImageTaskCenter admin />
        <Toaster />
      </>
    )
    await user.click(
      await screen.findByRole('button', { name: 'Terminate current page (2)' })
    )
    const confirmation = await screen.findByRole('alertdialog', {
      name: 'Terminate media tasks',
    })
    vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout'] })
    try {
      fireEvent.click(
        within(confirmation).getByRole('button', { name: 'Continue' })
      )
      await act(async () => {
        await vi.advanceTimersByTimeAsync(50)
      })
      const summary = failure
        ? 'Task termination: 1 succeeded, 1 failed'
        : 'Tasks terminated: 2'
      expect(screen.getByText(summary)).toBeVisible()
      if (failure) {
        expect(
          screen.getByText('asyncimg_second: Termination unavailable')
        ).toBeVisible()
      }
      if (dismiss) {
        fireEvent.click(screen.getByRole('button', { name: 'Close toast' }))
      }
      await act(async () => {
        await vi.advanceTimersByTimeAsync(dismiss ? 400 : 8500)
      })
      expect(screen.queryByText(summary)).not.toBeInTheDocument()
      expect(
        screen.queryByText('asyncimg_second: Termination unavailable')
      ).not.toBeInTheDocument()
      expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument()
    } finally {
      toast.dismiss()
      vi.useRealTimers()
    }
  }
)

test('user details hide admin routing, references and account history even if a fixture includes them', async () => {
  mount(
    <ImageTaskDetails
      id={task.id}
      admin={false}
      userId={101}
      canManage={false}
      onClose={vi.fn()}
      onManage={vi.fn()}
    />
  )
  await screen.findByText('Studio key')
  expect(screen.getByText('Creative group')).toBeVisible()
  for (const text of [
    'Creative account',
    'Sunburst upstream',
    'Previous upstream',
    'Account attempts and reconciliation',
    'admin-only-event-canary',
  ]) {
    expect(screen.queryByText(text)).not.toBeInTheDocument()
  }
  expect(
    screen.queryByRole('button', { name: /Copy URL.*Reference image/ })
  ).not.toBeInTheDocument()
  expect(
    screen.queryByRole('button', { name: /Open in new tab.*Reference image/ })
  ).not.toBeInTheDocument()
  expect(
    screen.queryByRole('button', { name: 'Copy all reference image URLs' })
  ).not.toBeInTheDocument()
  expect(
    screen.queryByRole('button', { name: 'Terminate' })
  ).not.toBeInTheDocument()
  expect(
    await screen.findByRole('button', { name: 'Download image' })
  ).toBeVisible()
  expect(
    screen.queryByRole('button', { name: 'Archive to server' })
  ).not.toBeInTheDocument()
  expect(getImageTask).toHaveBeenCalledWith(
    false,
    task.id,
    expect.any(AbortSignal)
  )
})

test.each([false, true])(
  'administrators with read permission cannot select or terminate tasks (mobile=%s)',
  async (mobile) => {
    if (mobile) setMobileViewport()
    useAuthStore.getState().auth.setUser({
      id: 101,
      username: 'auditor',
      role: 10,
      permissions: {
        admin_permissions: { async_image_task: { read: true, manage: false } },
      },
    })
    vi.mocked(getImageTasks).mockResolvedValue({
      items: [{ ...task, media_type: 'video', status: 'processing' }],
      total: 1,
      pages: 1,
      stats: {},
    })
    mount(<ImageTaskCenter admin />)
    await screen.findAllByText('Sunburst upstream')
    expect(screen.queryByRole('checkbox')).not.toBeInTheDocument()
    expect(
      screen.queryByRole('button', { name: /Terminate|End task and refund/ })
    ).not.toBeInTheDocument()
  }
)

test('success rate excludes unfinished tasks and stays undefined before any terminal result', () => {
  expect(
    imageTaskSuccessRate({
      succeeded: 96,
      failed: 4,
      queued: 300,
      processing: 50,
    })
  ).toBe(96)
  expect(imageTaskSuccessRate({ queued: 300 })).toBeNull()
  expect(imageTaskSuccessRate({ succeeded: 0, failed: 4 })).toBe(0)
})

test('existing standard image previews retain their image URL and copy action', async () => {
  const user = userEvent.setup()
  mount(
    <ImageDialog
      imageUrl='https://example.com/standard.png'
      open
      onOpenChange={vi.fn()}
    />
  )
  const preview = await screen.findByRole('dialog', { name: 'Image Preview' })
  expect(
    within(preview).getByText('https://example.com/standard.png')
  ).toBeVisible()
  expect(
    within(preview).getByRole('button', { name: 'Copy to clipboard' })
  ).toBeVisible()
  await user.click(
    within(preview).getByRole('button', { name: 'Copy to clipboard' })
  )
  expect(await navigator.clipboard.readText()).toBe(
    'https://example.com/standard.png'
  )
})

test('protected video details load bytes with the session and release the preview URL', async () => {
  const blob = new Blob(['private video'], { type: 'video/mp4' })
  const revokeObjectURL = vi.fn()
  vi.stubGlobal(
    'URL',
    class extends URL {
      static createObjectURL = vi.fn(() => 'blob:private-canvas-video')
      static revokeObjectURL = revokeObjectURL
    }
  )
  try {
    const link = '/api/user/media-tasks/private-video/results/video/view'
    vi.mocked(authenticatedMediaBlob).mockResolvedValue(blob)
    vi.mocked(getImageTask).mockResolvedValue({
      ...detail,
      task: { ...task, media_type: 'video', status: 'succeeded' },
      results: [
        {
          ...detail.results[0],
          url: link,
          view_url: link,
          authenticated: true,
          content_type: 'video/mp4',
        },
      ],
    })
    const view = mount(
      <ImageTaskDetails
        id={task.id}
        admin={false}
        userId={101}
        onClose={vi.fn()}
        canManage={false}
        onManage={vi.fn()}
      />
    )
    await waitFor(() =>
      expect(document.querySelector('video')).toHaveAttribute(
        'src',
        'blob:private-canvas-video'
      )
    )
    expect(authenticatedMediaBlob).toHaveBeenCalledWith(
      link,
      expect.any(AbortSignal)
    )
    expect(screen.getByText('Download').closest('a')).toHaveAttribute(
      'href',
      'blob:private-canvas-video'
    )
    expect(screen.queryByText('Copy link')).toBeNull()
    view.unmount()
    expect(revokeObjectURL).toHaveBeenCalledWith('blob:private-canvas-video')
  } finally {
    vi.unstubAllGlobals()
  }
})

test('video task details play local results and refresh an expired link', async () => {
  const user = userEvent.setup()
  const link = '/v1/media/objects/local-video?expires=1789690000&access=example'
  const video = {
    ...task,
    media_type: 'video' as const,
    provider: 'sora',
    platform: 'sora',
    request_type: 'text_to_video',
    status: 'succeeded',
    billing_status: 'settled',
    storage_status: 'succeeded',
    cost: 0.5,
  }
  vi.mocked(getImageTask).mockResolvedValue({
    task: video,
    events: [],
    results: [{ ...detail.results[0], url: link, view_url: link }],
  })
  mount(
    <ImageTaskDetails
      id={video.task_id}
      admin={false}
      userId={101}
      onClose={() => {}}
      canManage={false}
      onManage={() => {}}
    />
  )
  await screen.findByText('Generated videos')
  expect(document.querySelector('video')).toHaveAttribute('src', link)
  expect(screen.getByText('Download').closest('a')).toHaveAttribute(
    'href',
    link
  )
  const calls = vi.mocked(getImageTask).mock.calls.length
  await user.click(screen.getByRole('button', { name: 'Refresh link' }))
  await waitFor(() =>
    expect(vi.mocked(getImageTask).mock.calls.length).toBeGreaterThan(calls)
  )
  expect(document.body).not.toHaveTextContent('secret-fingerprint-canary')
})

test('refreshing a failed video retries the same file URL without an automatic reload loop', async () => {
  const user = userEvent.setup()
  const link = '/v1/media/files/vid_0123456789abcdef0123456789abcdef.mp4'
  vi.mocked(getImageTask).mockResolvedValue({
    ...detail,
    task: {
      ...task,
      media_type: 'video',
      status: 'succeeded',
      storage_status: 'succeeded',
    },
    results: [{ ...detail.results[0], url: link, view_url: link }],
  })
  mount(
    <ImageTaskDetails
      id={task.id}
      admin={false}
      userId={101}
      onClose={vi.fn()}
      canManage={false}
      onManage={vi.fn()}
    />
  )

  await screen.findByText('Generated videos')
  const failedVideo = document.querySelector('video')
  assert(failedVideo)
  expect(failedVideo).toHaveAttribute('src', link)
  const calls = vi.mocked(getImageTask).mock.calls.length
  fireEvent.error(failedVideo)
  await waitFor(() =>
    expect(vi.mocked(getImageTask).mock.calls.length).toBeGreaterThan(calls)
  )
  expect(document.querySelector('video')).toBe(failedVideo)

  await user.click(screen.getByRole('button', { name: 'Refresh link' }))
  expect(failedVideo).not.toBeInTheDocument()
  expect(document.querySelector('video')).toHaveAttribute('src', link)
})

test.each([false, true])(
  'authenticated image results preview and download through the session client (admin=%s)',
  async (admin) => {
    const blob = new Blob(['private image'], { type: 'image/png' })
    const createObjectURL = vi.fn(() => 'blob:private-canvas-image')
    const revokeObjectURL = vi.fn()
    vi.stubGlobal(
      'URL',
      class extends URL {
        static createObjectURL = createObjectURL
        static revokeObjectURL = revokeObjectURL
      }
    )
    try {
      const link = `/api/${admin ? 'admin' : 'user'}/async-image-tasks/${task.id}/results/0/view`
      vi.mocked(imageBlob).mockResolvedValue(blob)
      vi.mocked(getImageTask).mockResolvedValue({
        ...detail,
        task: { ...task, status: 'succeeded' },
        results: [
          {
            ...detail.results[0],
            url: link,
            view_url: link,
            source: 'upstream',
            authenticated: true,
          },
        ],
      } as ImageTaskDetail)
      const view = mount(
        <ImageTaskDetails
          id={task.id}
          admin={admin}
          userId={101}
          canManage={admin}
          onClose={vi.fn()}
          onManage={vi.fn()}
        />
      )
      await waitFor(() =>
        expect(screen.getByAltText('Generated image')).toHaveAttribute(
          'src',
          'blob:private-canvas-image'
        )
      )
      expect(imageBlob).toHaveBeenCalledWith(
        link,
        expect.any(AbortSignal),
        true
      )
      expect(screen.queryByRole('button', { name: 'Copy link' })).toBeNull()
      const download = vi
        .spyOn(HTMLAnchorElement.prototype, 'click')
        .mockImplementation(() => {})
      await userEvent
        .setup()
        .click(screen.getByRole('button', { name: 'Download image' }))
      expect(download).toHaveBeenCalledOnce()
      expect(createObjectURL).toHaveBeenCalledWith(blob)
      download.mockRestore()
      view.unmount()
      expect(revokeObjectURL).toHaveBeenCalledWith('blob:private-canvas-image')
    } finally {
      vi.unstubAllGlobals()
    }
  }
)

test('failed image downloads show the upstream link without a local archive action', async () => {
  const user = userEvent.setup()
  const link = 'https://cdn.example.com/image.png?signature=for-owner'
  vi.mocked(getImageTask).mockResolvedValue({
    task: {
      ...task,
      status: 'failed',
      error_code: 'result_download_failed',
      result_count: 1,
    },
    events: [
      {
        id: 1,
        event_type: 'upstream_result_received',
        status: 'upstream_succeeded',
        message: '',
        created_at: 1789600000,
      },
    ],
    results: [
      {
        ...detail.results[0],
        url: link,
        view_url: link,
        source: 'upstream',
        width: 0,
        height: 0,
        byte_size: 0,
      },
    ],
  })
  mount(
    <ImageTaskDetails
      id={task.id}
      admin={false}
      userId={101}
      canManage={false}
      onClose={vi.fn()}
      onManage={vi.fn()}
    />
  )
  await screen.findByText('Upstream link')
  expect(screen.getByAltText('Generated image')).toHaveAttribute('src', link)
  expect(
    screen.queryByRole('button', { name: 'Archive to server' })
  ).not.toBeInTheDocument()
  const openWindow = vi.spyOn(window, 'open').mockImplementation(() => null)
  await user.click(screen.getByRole('button', { name: 'Download image' }))
  expect(openWindow).toHaveBeenCalledWith(link, '_blank', 'noopener,noreferrer')
  openWindow.mockRestore()
  await user.click(screen.getByRole('button', { name: 'Copy link' }))
  expect(await navigator.clipboard.readText()).toBe(link)
})

test.each([
  { admin: false, canManage: false, canResume: true, allowed: true },
  { admin: true, canManage: true, canResume: true, allowed: true },
  { admin: true, canManage: false, canResume: true, allowed: false },
  { admin: false, canManage: false, canResume: false, allowed: false },
])(
  'video upstream fallback refresh uses recovery only when allowed: %j',
  async ({ admin, canManage, canResume, allowed }) => {
    const user = userEvent.setup()
    const onManage = vi.fn()
    const link = 'https://cdn.example.com/video.mp4?signature=for-owner'
    vi.mocked(getImageTask).mockResolvedValue({
      task: {
        ...task,
        media_type: 'video',
        request_type: 'text_to_video',
        status: 'succeeded',
        storage_status: 'upstream',
        billing_status: 'settled',
        can_resume: canResume,
      },
      events: [],
      results: [
        {
          ...detail.results[0],
          url: link,
          view_url: link,
          source: 'upstream',
          byte_size: 0,
        },
      ],
    })
    mount(
      <ImageTaskDetails
        id={task.id}
        admin={admin}
        userId={101}
        canManage={canManage}
        onClose={vi.fn()}
        onManage={onManage}
      />
    )
    await screen.findByText('Upstream link')
    expect(document.querySelector('video')).toHaveAttribute('src', link)
    const refresh = screen.queryByRole('button', { name: 'Refresh link' })
    if (allowed) {
      expect(refresh).toBeVisible()
      await user.click(screen.getByRole('button', { name: 'Refresh link' }))
      expect(onManage).toHaveBeenCalledWith('resume')
    } else {
      expect(refresh).not.toBeInTheDocument()
    }
    expect(screen.getByText('Download').closest('a')).toHaveAttribute(
      'href',
      link
    )
  }
)
