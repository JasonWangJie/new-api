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
import { describe, expect, it } from 'vitest'

import type { ImageModel } from '../../types'
import { asyncImageGuide } from '../guide-content'
import {
  buildImageRequest,
  extractImageResponse,
  imageFileExtension,
  imageRequestDimensions,
  terminalImageStatus,
} from '../image-request'

const model: ImageModel = {
  id: 'image-model',
  label: 'Image model',
  platform: 'openai',
  mode: 'async',
  protocol: 'openai_async',
  available: true,
  capability: { max_output_images: 128, max_reference_images: 3 },
}
const options = {
  model,
  prompt: 'A vase',
  parts: [],
  resolution: '1K',
  ratio: '21:9',
  count: 1,
  quality: 'high',
  format: 'png',
  background: 'opaque',
}
describe('capability-driven image request contracts', () => {
  it('submits the Seedream 5.5 4K pixel preset to an OpenAI-compatible provider', () => {
    const request = buildImageRequest({
      ...options,
      model: { ...model, id: 'seedream-5.5', provider: 'newapi' },
      resolution: '4K',
      ratio: '21:9',
    })
    expect(JSON.parse(request.body)).toMatchObject({ size: '4399x1885' })
  })

  it('documents all eight Seedream 5.5 4K presets and the 16:9 request', () => {
    const seedream = asyncImageGuide('https://gateway.example').find(
      (section) => section.id === 'seedream-5-5'
    )
    expect(seedream?.parameters).toHaveLength(8)
    expect(seedream?.parameters).toContainEqual(['16:9', '3840x2160'])
    const example = seedream?.examples.find((item) => item.title === '4K')
    expect(JSON.parse(example?.code ?? '{}')).toMatchObject({
      model: 'seedream-5.5',
      resolution: '4K',
      aspect_ratio: '16:9',
    })
  })

  it('submits the configured 8K tier on an OpenAI-compatible async provider', () => {
    const request = buildImageRequest({
      ...options,
      model: {
        ...model,
        provider: 'newapi',
        protocol: 'openai_images',
        capability: { ...model.capability, resolutions: ['1K', '8K'] },
      },
      resolution: '8K',
      ratio: '16:9',
    })
    expect(JSON.parse(request.body)).toMatchObject({
      resolution: '8K',
      aspect_ratio: '16:9',
    })
  })

  it('rejects a ratio for an explicitly fixed mixed AUTO capability instead of submitting a rejected upstream specification', () => {
    expect(() =>
      buildImageRequest({
        ...options,
        model: {
          ...model,
          platform: 'mixed',
          protocol: 'openai_images',
          supported_parameters: ['model', 'prompt', 'n'],
          capability: { ...model.capability, resolutions: ['AUTO'] },
        },
        resolution: 'AUTO',
        ratio: '1:1',
        quality: '',
        format: '',
        background: '',
      })
    ).toThrow('Unsupported image dimensions')
  })
  it('preserves legacy mixed AUTO dimensions when the provider has not declared supported parameter metadata', () => {
    const request = buildImageRequest({
      ...options,
      model: {
        ...model,
        platform: 'mixed',
        protocol: 'openai_images',
        capability: { ...model.capability, resolutions: ['AUTO'] },
      },
      resolution: 'AUTO',
      ratio: '4:3',
    })
    expect(JSON.parse(request.body)).toMatchObject({
      resolution: 'AUTO',
      aspect_ratio: '4:3',
    })
  })
  it.each([
    {
      name: 'fixed image dimensions',
      parameters: [],
      resolution: 'AUTO',
      ratio: 'auto',
      dimensions: { resolution: 'AUTO' },
    },
    {
      name: 'fixed image resolution with a configurable ratio',
      parameters: ['ratio', 'aspect_ratio'],
      resolution: 'AUTO',
      ratio: '4:3',
      dimensions: { resolution: 'AUTO', aspect_ratio: '4:3' },
    },
    {
      name: 'named resolution and ratio',
      parameters: ['size', 'resolution', 'ratio', 'aspect_ratio'],
      resolution: '2K',
      ratio: '4:3',
      dimensions: { resolution: '2K', aspect_ratio: '4:3' },
    },
    {
      name: 'pixel dimensions',
      parameters: ['size', 'width', 'height'],
      resolution: '2K',
      ratio: '4:3',
      dimensions: { size: '2048x1536' },
    },
  ])(
    'builds TabTab $name using mapped capability metadata for an alias',
    (spec) => {
      const current: ImageModel = {
        ...model,
        id: 'customer-image-alias',
        platform: 'tabtab',
        provider: 'tabtab',
        protocol: 'openai_images',
        supported_parameters: ['model', 'prompt', 'n', ...spec.parameters],
        supports_reference_generation: true,
        capability: { max_output_images: 1, max_reference_images: 3 },
      }
      const request = buildImageRequest({
        ...options,
        model: current,
        resolution: spec.resolution,
        ratio: spec.ratio,
        quality: '',
        format: '',
        background: '',
      })
      expect(request.url).toBe('/v1/images/generations_async')
      expect(JSON.parse(request.body)).toEqual({
        model: 'customer-image-alias',
        provider: 'tabtab',
        prompt: 'A vase',
        n: 1,
        ...spec.dimensions,
      })
      expect(
        imageRequestDimensions(current, spec.resolution, spec.ratio)?.size
      ).toBe(spec.dimensions.size)
    }
  )
  it.each([
    { parameters: [], resolution: '1K', ratio: 'auto', quality: '' },
    { parameters: [], resolution: 'AUTO', ratio: '4:3', quality: '' },
    {
      parameters: ['size', 'resolution', 'aspect_ratio'],
      resolution: '4K',
      ratio: '4:3',
      quality: '',
    },
    {
      parameters: ['size', 'resolution', 'aspect_ratio'],
      resolution: '1K',
      ratio: 'auto',
      quality: '',
    },
    {
      parameters: ['aspect_ratio'],
      resolution: 'AUTO',
      ratio: '4:3',
      quality: 'high',
    },
  ])(
    'rejects unsupported TabTab settings before submission: $resolution $ratio $quality',
    (spec) => {
      expect(() =>
        buildImageRequest({
          ...options,
          ...spec,
          model: {
            ...model,
            provider: 'tabtab',
            supported_parameters: spec.parameters,
            capability: { ...model.capability, resolutions: ['1K', '2K'] },
          },
          format: '',
          background: '',
        })
      ).toThrow()
    }
  )
  it('rejects a resolution outside the selected model capabilities before submission', () => {
    expect(() =>
      buildImageRequest({
        ...options,
        model: {
          ...model,
          platform: 'mixed',
          protocol: 'openai_images',
          capability: { ...model.capability, resolutions: ['2K'] },
        },
        resolution: '1K',
      })
    ).toThrow('Invalid image request')
  })

  it.each([false, true])(
    'submits a mixed image request with references=%s without provider or routing parameters',
    (withReferences) => {
      const request = buildImageRequest({
        ...options,
        model: {
          ...model,
          platform: 'mixed',
          protocol: 'openai_images',
          supports_edit: true,
        },
        parts: withReferences
          ? [
              {
                type: 'image_url',
                image_url: { url: 'https://example.com/cabinet.png' },
              },
            ]
          : [],
      })
      expect(request.url).toBe(
        withReferences
          ? '/v1/images/edits_async'
          : '/v1/images/generations_async'
      )
      expect(JSON.parse(request.body)).toEqual({
        model: model.id,
        prompt: 'A vase',
        n: 1,
        resolution: '1K',
        aspect_ratio: '21:9',
        quality: 'high',
        output_format: 'png',
        background: 'opaque',
        ...(withReferences
          ? { images: [{ image_url: 'https://example.com/cabinet.png' }] }
          : {}),
      })
    }
  )
  it('reports exact submitted dimensions and marks approximate aspect ratios', () => {
    const current: ImageModel = { ...model, mode: 'realtime' }
    const dimensions = imageRequestDimensions(current, '1K', '16:9')
    expect(dimensions).toEqual({ size: '1536x1024', approximate: true })
    expect(
      JSON.parse(
        buildImageRequest({ ...options, model: current, ratio: '16:9' }).body
      ).size
    ).toBe(dimensions?.size)
    expect(imageRequestDimensions(current, '2K', '16:9')).toEqual({
      size: '2048x1152',
      approximate: false,
    })
    expect(
      imageRequestDimensions(
        {
          ...model,
          provider: 'newapi',
          supported_parameters: ['output_resolution'],
        },
        '1K',
        '16:9'
      )
    ).toBeUndefined()
  })
  it('provides valid provider-free examples for image generation, video and shared media endpoints', () => {
    const examples = asyncImageGuide('https://gateway.example').flatMap(
      (section) => section.examples.map((example) => example.code)
    )
    const bodies: Record<string, unknown>[] = []
    for (const example of examples) {
      if (example.startsWith('{')) {
        expect(() => JSON.parse(example)).not.toThrow()
      }
      const body = /--data '([\s\S]+)'$/.exec(example)?.[1]
      if (body) {
        const request = JSON.parse(body) as Record<string, unknown>
        expect(request).not.toHaveProperty('provider')
        if (request.model === 'gemini-nano-banana-3') {
          expect(['layers', 'svg_layers']).toContain(request.output_mode)
          continue
        }
        expect(request.model).toMatch(/^YOUR_.*MODEL$/)
        bodies.push(request)
      }
    }
    expect(bodies).toHaveLength(7)
    const commands = examples.join('\n')
    for (const path of [
      '/v1/images/generations_async',
      '/v1/images/edits_async',
      '/v1/videos/generations_async',
      '/v1/videos/edits_async',
      '/v1/videos/extensions_async',
      '/v1/media/tasks_async/YOUR_TASK_ID',
      '/v1/media/tasks_async/stats',
    ]) {
      expect(commands).toContain(path)
    }
    const image = examples
      .filter((example) => example.startsWith('{'))
      .map((example) => JSON.parse(example))
      .find((example) => example.media_type === 'image')
    expect(image).toMatchObject({
      status: 'succeeded',
      storage_status: 'succeeded',
      data: [
        {
          url: expect.stringContaining(
            'https://gateway.example/v1/media/files/'
          ),
        },
        { url: 'https://images.example.com/i/example.png' },
      ],
    })
  })
  it('keeps reference-media generation distinct from paired-frame generation', () => {
    const video = asyncImageGuide('https://gateway.example').find(
      (section) => section.id === 'video'
    )
    expect(video).toBeDefined()
    const examples = video?.examples ?? []
    expect(examples).toHaveLength(3)
    for (const example of examples) {
      expect(example.title).toBeTruthy()
      expect(example.description).toBeTruthy()
    }
    const bodies = examples.map((example) => {
      const body = /--data '([\s\S]+)'$/.exec(example.code)?.[1]
      expect(body).toBeDefined()
      return JSON.parse(body ?? '') as Record<string, unknown>
    })
    const references = bodies.find((body) => 'reference_images' in body)
    expect(references).toMatchObject({
      reference_images: ['https://cdn.example/character.png'],
      reference_videos: ['https://cdn.example/motion.mp4'],
      reference_audios: ['https://cdn.example/voice.mp3'],
    })
    expect(references).not.toHaveProperty('image')
    expect(references).not.toHaveProperty('last_frame')
    expect(references).not.toHaveProperty('video_input')
    const frames = bodies.find((body) => 'last_frame' in body)
    expect(frames).toMatchObject({
      image: 'https://cdn.example/first.png',
      last_frame: 'https://cdn.example/last.png',
    })
    expect(frames).not.toHaveProperty('reference_images')
  })
  it('sends explicit async aliases and native realtime dimensions without switching mode', () => {
    const async = buildImageRequest(options)
    expect(async.url).toBe('/v1/images/generations_oa')
    expect(JSON.parse(async.body)).toMatchObject({
      resolution: '1K',
      aspect_ratio: '21:9',
      n: 1,
    })
    const realtime = buildImageRequest({
      ...options,
      model: { ...model, mode: 'realtime' },
    })
    expect(realtime.url).toBe('/v1/images/generations')
    expect(JSON.parse(realtime.body).size).toBe('2384x1024')
  })
  it.each([
    { resolution: '1K', ratio: '16:9' },
    { resolution: '1K', ratio: '4:3' },
    { resolution: '2K', ratio: '4:3' },
    { resolution: '2K', ratio: 'auto' },
  ])(
    'preserves $resolution and $ratio for New API models declaring output_resolution',
    ({ resolution, ratio }) => {
      const request = buildImageRequest({
        ...options,
        resolution,
        ratio,
        model: {
          ...model,
          provider: 'newapi',
          supported_parameters: ['output_resolution', 'aspect_ratio'],
          supports_reference_generation: true,
        },
        parts: [
          {
            type: 'image_url',
            image_url: { url: 'data:image/png;base64,aW1hZ2U=' },
          },
        ],
      })
      const body = JSON.parse(request.body)
      expect(request.url).toBe('/v1/images/generations_async')
      expect(body).toMatchObject({
        resolution,
        images: [{ image_url: 'data:image/png;base64,aW1hZ2U=' }],
      })
      expect(body).not.toHaveProperty('size')
      if (ratio === 'auto') expect(body).not.toHaveProperty('aspect_ratio')
      else expect(body.aspect_ratio).toBe(ratio)
    }
  )
  it.each([
    { provider: 'newapi', supported_parameters: undefined },
    { provider: 'openai', supported_parameters: ['output_resolution'] },
  ])(
    'keeps pixel sizes for $provider without the New API output_resolution capability',
    ({ provider, supported_parameters }) => {
      const request = buildImageRequest({
        ...options,
        ratio: '16:9',
        model: { ...model, provider, supported_parameters },
      })
      const body = JSON.parse(request.body)
      expect(body.size).toBe('1536x1024')
      expect(body).not.toHaveProperty('resolution')
      expect(body).not.toHaveProperty('aspect_ratio')
    }
  )
  it('rejects unavailable capabilities, zero or excessive counts and excessive reference images', () => {
    for (const count of [0, 129, Number.NaN]) {
      expect(() => buildImageRequest({ ...options, count })).toThrow()
    }
    expect(() =>
      buildImageRequest({ ...options, model: { ...model, available: false } })
    ).toThrow()
    expect(() =>
      buildImageRequest({
        ...options,
        parts: Array.from({ length: 4 }, () => ({
          type: 'image_url' as const,
          image_url: { url: 'https://example.com/reference.png' },
        })),
      })
    ).toThrow()
  })
  it('keeps BB alternating parts in order and honors SC protocol capabilities', () => {
    const parts = [
      {
        type: 'image_url' as const,
        image_url: { url: 'https://example.com/reference.png' },
      },
      { type: 'text' as const, text: 'Change the light' },
    ]
    const bb = buildImageRequest({
      ...options,
      parts,
      model: { ...model, platform: 'gemini', protocol: 'gemini_bb' },
    })
    expect(bb.url).toBe('/v1/chat/completions_gm')
    expect(JSON.parse(bb.body).messages[0].content).toEqual([
      { type: 'text', text: 'A vase' },
      ...parts,
    ])
    const sc = buildImageRequest({
      ...options,
      parts,
      model: { ...model, platform: 'gemini', protocol: 'gemini_sc' },
    })
    expect(sc.url).toBe('/v1/images/generations_sc')
    expect(JSON.parse(sc.body)).toMatchObject({
      prompt: 'A vase\nChange the light',
      image_urls: ['https://example.com/reference.png'],
    })
  })
  it('captures every returned image and keeps retryable post-processing in the polling state', () => {
    expect(
      extractImageResponse({
        data: [
          { url: 'https://example.com/one.png' },
          { url: 'https://example.com/two.png' },
        ],
      })
    ).toHaveLength(2)
    expect(
      extractImageResponse({
        candidates: [
          {
            content: {
              parts: [
                { inlineData: { mimeType: 'image/jpeg', data: '/9j/' } },
                { inlineData: { mimeType: 'image/png', data: 'iVBOR' } },
              ],
            },
          },
        ],
      })
    ).toEqual(['data:image/jpeg;base64,/9j/', 'data:image/png;base64,iVBOR'])
    expect(terminalImageStatus('storage_failed', 1234)).toBe(false)
    expect(terminalImageStatus('storage_failed', 0)).toBe(true)
    expect(terminalImageStatus('execution_unknown')).toBe(true)
  })

  it.each([
    { mime: 'image/gif', extension: 'gif', body: 'GIF89a' },
    { mime: 'image/gif', extension: 'gif', body: 'GIF87a' },
    {
      mime: 'image/svg+xml',
      extension: 'svg',
      body: '<svg xmlns="http://www.w3.org/2000/svg" width="2" height="2"/>',
    },
    {
      mime: 'image/svg+xml',
      extension: 'svg',
      body: '\xef\xbb\xbf<?xml version="1.0"?>\n<!-- generated vector -->\n<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 2 2"/>',
    },
  ])(
    'preserves $mime base64 output bytes and download extension',
    ({ mime, extension, body }) => {
      const encoded = btoa(body)
      expect(extractImageResponse({ data: [{ b64_json: encoded }] })).toEqual([
        `data:${mime};base64,${encoded}`,
      ])
      expect(imageFileExtension(mime)).toBe(extension)
      expect(imageFileExtension(`${mime.toUpperCase()}; charset=utf-8`)).toBe(
        extension
      )
    }
  )
})
