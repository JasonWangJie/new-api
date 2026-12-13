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
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import i18next from 'i18next'
import { afterEach, expect, test, vi } from 'vitest'

import zhTW from '@/i18n/locales/zh-TW.json'
import { copyToClipboard } from '@/lib/copy-to-clipboard'

import { AsyncImageGuide } from '../guide'

vi.mock('@/hooks/use-status', () => ({
  useStatus: () => ({
    status: { server_address: 'https://gateway.example/v1/' },
  }),
}))
vi.mock('@/lib/copy-to-clipboard', () => ({
  copyToClipboard: vi.fn().mockResolvedValue(true),
}))

afterEach(async () => {
  await i18next.changeLanguage('en')
  i18next.removeResourceBundle('zhTW', 'translation')
})

test('lists a purpose beside every endpoint in the API overview', () => {
  render(<AsyncImageGuide />)

  const endpoints = within(screen.getByRole('table', { name: 'API Endpoints' }))
  expect(endpoints.getByRole('columnheader', { name: 'Purpose' })).toBeVisible()
  const rows = [
    [
      'POST',
      '/v1/images/generations_async',
      'Generate images from text or supported references',
    ],
    [
      'POST',
      '/v1/images/edits_async',
      'Edit an image from a prompt and reference images',
    ],
    ['POST', '/v1/images/upscales_async', 'Submit an image upscale task'],
    [
      'GET',
      '/v1/images/upscales_async/{task_id}',
      'Check upscale status and get the result link',
    ],
    [
      'POST',
      '/v1/videos/generations_async',
      'Generate video from text, supported references, or first and last frames',
    ],
    ['POST', '/v1/videos/edits_async', 'Edit an existing video'],
    ['POST', '/v1/videos/extensions_async', 'Extend an existing video'],
    [
      'GET',
      '/v1/media/tasks_async/{task_id}',
      'Check tasks and get results for image generation, image editing, or video',
    ],
    [
      'GET',
      '/v1/media/tasks_async/stats',
      "Get today's combined image and video task statistics",
    ],
  ]
  expect(endpoints.getAllByRole('row')).toHaveLength(rows.length + 1)
  for (const [method, path, purpose] of rows) {
    const row = endpoints.getByRole('row', {
      name: (name) => name.startsWith(`${method} ${path} `),
    })
    expect(within(row).getByRole('cell', { name: purpose })).toBeVisible()
  }
})

test('shows dedicated upscale endpoints and a navigable guide section', () => {
  render(<AsyncImageGuide />)

  expect(
    screen.getByRole('link', { name: 'Image upscale API docs' })
  ).toHaveAttribute('href', '/image-upscale-api-docs')
  expect(
    within(screen.getByRole('navigation', { name: 'On this page' })).getByRole(
      'link',
      { name: 'Image upscale' }
    )
  ).toHaveAttribute('href', '#image-guide-upscale')
  const heading = screen.getByRole('heading', { name: 'Image upscale' })
  const section = heading.closest('section')
  expect(section).toHaveAttribute('id', 'image-guide-upscale')
  expect(section).toHaveTextContent(
    'Poll the returned query_url with the same API key.'
  )
  const endpoints = screen.getByRole('table', {
    name: 'Image upscale',
  })
  expect(endpoints.closest('section')).toBe(section)
  expect(
    within(endpoints).getByRole('row', {
      name: 'POST /v1/images/upscales_async JSON / multipart Submit an image upscale task',
    })
  ).toBeVisible()
  expect(
    within(endpoints).getByRole('row', {
      name: 'GET /v1/images/upscales_async/{task_id} JSON Check upscale status and get the result link',
    })
  ).toBeVisible()
  expect(
    screen.getByText(/scales from 1\.0 to 4\.0 in steps of 0\.1/)
  ).toHaveTextContent(
    'attempts to use a file in the same task if the remote download fails'
  )
})

test('one example per image or video scenario uses a model placeholder and copies only its request', async () => {
  render(<AsyncImageGuide />)
  const scenarios = [
    [
      'Generate an image from text',
      'YOUR_IMAGE_MODEL',
      '/v1/images/generations_async',
    ],
    [
      'Edit a reference image',
      'YOUR_IMAGE_EDIT_MODEL',
      '/v1/images/edits_async',
    ],
    [
      'Generate a video from text',
      'YOUR_VIDEO_MODEL',
      '/v1/videos/generations_async',
    ],
    [
      'Generate a video with reference media',
      'YOUR_VIDEO_REFERENCE_MODEL',
      '/v1/videos/generations_async',
    ],
    [
      'Generate a video between first and last frames',
      'YOUR_VIDEO_KEYFRAME_MODEL',
      '/v1/videos/generations_async',
    ],
    [
      'Edit an existing video',
      'YOUR_VIDEO_EDIT_MODEL',
      '/v1/videos/edits_async',
    ],
    [
      'Extend an existing video',
      'YOUR_VIDEO_EXTEND_MODEL',
      '/v1/videos/extensions_async',
    ],
  ]
  for (const [title, model, endpoint] of scenarios) {
    const example = screen.getByRole('group', { name: title })
    const command = example.querySelector('pre code')?.textContent ?? ''
    const body = JSON.parse(command.match(/--data '([\s\S]*)'$/)?.[1] ?? '{}')
    expect(command).toContain(`https://gateway.example${endpoint}`)
    expect(command).not.toContain('/v1/v1/')
    expect(body.model).toBe(model)
    expect(body).not.toHaveProperty('provider')
    expect(
      within(example).getByRole('button', { name: `Copy ${title}` })
    ).toBeEnabled()
  }
  const requests = screen
    .getAllByRole('group')
    .filter((group) =>
      group.querySelector('pre code')?.textContent?.includes('--data ')
    )
  expect(requests).toHaveLength(scenarios.length + 2)
  for (const [title, mode, endpoint] of [
    [
      'Split a reference image into PNG layers',
      'layers',
      '/v1/images/edits_async',
    ],
    [
      'Generate a layered SVG from text',
      'svg_layers',
      '/v1/images/generations_async',
    ],
  ]) {
    const example = screen.getByRole('group', { name: title })
    const command = example.querySelector('pre code')?.textContent ?? ''
    const body = JSON.parse(command.match(/--data '([\s\S]*)'$/)?.[1] ?? '{}')
    expect(command).toContain(`https://gateway.example${endpoint}`)
    expect(body).toMatchObject({
      model: 'gemini-nano-banana-3',
      output_mode: mode,
    })
    expect(body).not.toHaveProperty('provider')
  }
  const edit = screen.getByRole('group', { name: 'Edit a reference image' })
  expect(edit).toHaveTextContent('"image": "https://cdn.example/source.png"')
  await userEvent
    .setup()
    .click(
      within(edit).getByRole('button', { name: 'Copy Edit a reference image' })
    )
  expect(copyToClipboard).toHaveBeenCalledWith(
    edit.querySelector('pre code')?.textContent
  )
})

test('output options state model scope and frame bounds without adding format-specific request cards', () => {
  render(<AsyncImageGuide />)
  expect(
    screen.getByText(/GIF and SVG output_format values and frame controls/)
  ).toHaveTextContent('gpt-image-2.6-flare and gpt-image-2.6-sunburst')
  expect(screen.getByRole('row', { name: /frame_count/ })).toHaveTextContent(
    '2-16 frames, default 9'
  )
  expect(
    screen.getByRole('row', { name: /frame_duration_ms/ })
  ).toHaveTextContent('20-2000 milliseconds per frame, default 200')
  expect(
    screen.getByText(/Frame controls require output_format=gif/)
  ).toHaveTextContent('HTTP 400')
  expect(
    screen.getByText(/Frame values are requested settings/)
  ).toHaveTextContent('can differ upstream')
  expect(
    screen.getByText(/Poll query_url with the submitting API key/)
  ).toHaveTextContent('stage=completed and status=succeeded')
  const delivery = screen.getByText(
    /for both locally saved images and upstream links/
  )
  expect(delivery).toHaveTextContent('storage_status=succeeded')
  expect(delivery).toHaveTextContent('Public image queries omit result_source')
  expect(delivery).toHaveTextContent(
    'Keep polling during saving and settlement.'
  )
  expect(
    screen.getByText(/Statistics cover the authenticated user/)
  ).toHaveTextContent('across all API keys and workbench tasks')
  expect(
    screen.getByRole('group', { name: 'Completed image response' })
  ).toHaveTextContent('/v1/media/files/')
  expect(
    screen.getByRole('group', { name: 'Completed image response' })
  ).toHaveTextContent('https://images.example.com/i/example.png')
  expect(
    screen.getByText(/Image result links may use an external image host/)
  ).toBeVisible()
  expect(
    screen.getByText(/R2 image results use unsigned URLs/)
  ).toHaveTextContent("Local storage returns this site's file URLs")
  expect(
    screen.getByText(/selected independently for each image/)
  ).toHaveTextContent('allow redirects')
  expect(
    screen.getByText(
      /Storage channel changes preserve existing image locations/
    )
  ).toHaveTextContent('manual previews with a storage channel and image age')
  expect(
    screen.getByText(
      /Storage channel changes preserve existing image locations/
    )
  ).toHaveTextContent('Existing manual previews keep their original rules')
  expect(screen.getByText(/After confirmed image cleanup/)).toHaveTextContent(
    'result_expired=true with empty data'
  )
  expect(
    screen.queryByRole('group', { name: /OpenAI|xAI|Drama|Sora|Doubao/ })
  ).not.toBeInTheDocument()
})

test('Traditional Chinese translates scenarios, output options and polling while retaining section links', async () => {
  i18next.addResourceBundle('zhTW', 'translation', zhTW.translation)
  await i18next.changeLanguage('zhTW')
  render(<AsyncImageGuide />)
  const endpoints = within(
    screen.getByRole('table', { name: zhTW.translation['API Endpoints'] })
  )
  expect(endpoints.getByRole('columnheader', { name: '用途' })).toBeVisible()
  const upscaleRow = endpoints.getByRole('row', {
    name: /^POST \/v1\/images\/upscales_async /,
  })
  const purpose = zhTW.translation['Submit an image upscale task']
  expect(purpose).not.toBe('Submit an image upscale task')
  expect(within(upscaleRow).getByRole('cell', { name: purpose })).toBeVisible()
  expect(
    screen.getByRole('group', {
      name: zhTW.translation['Generate an image from text'],
    })
  ).toHaveTextContent('YOUR_IMAGE_MODEL')
  expect(
    screen.getByRole('link', { name: zhTW.translation['Image output options'] })
  ).toHaveAttribute('href', '#image-guide-gif-svg')
  expect(
    screen.getByRole('link', {
      name: zhTW.translation['Video generation scenarios'],
    })
  ).toHaveAttribute('href', '#image-guide-video')
  expect(
    screen.getByText(
      zhTW.translation['GIF only: optional integer, 2-16 frames, default 9.']
    )
  ).toBeVisible()
  expect(
    screen.getByText(
      zhTW.translation[
        'Poll query_url with the submitting API key. Stages are queued, generating, saving, completed and failed. Download data[].url after stage=completed and status=succeeded, provided result_expired is not true and data is available.'
      ]
    )
  ).toBeVisible()
  expect(
    screen.getByText(
      zhTW.translation[
        'If the service retries a confirmed image generation failure, the same task may return to queued or generating. Keep polling its original query_url until the task finishes.'
      ]
    )
  ).toHaveTextContent('請繼續輪詢原本的 query_url')
  expect(screen.getByText(/公開圖片查詢省略 result_source/)).toHaveTextContent(
    '儲存或結算期間請繼續輪詢'
  )
})
