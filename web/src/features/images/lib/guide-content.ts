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
import { SEEDREAM_55_4K_SIZES } from './image-request'

const ASYNC_IMAGE_UPSCALE_ENDPOINTS = [
  [
    'POST',
    '/v1/images/upscales_async',
    'JSON / multipart',
    'Submit an image upscale task',
  ],
  [
    'GET',
    '/v1/images/upscales_async/{task_id}',
    'JSON',
    'Check upscale status and get the result link',
  ],
] as const

export const ASYNC_IMAGE_ENDPOINTS = [
  [
    'POST',
    '/v1/images/generations_async',
    'JSON / multipart',
    'Generate images from text or supported references',
  ],
  [
    'POST',
    '/v1/images/edits_async',
    'JSON / multipart',
    'Edit an image from a prompt and reference images',
  ],
  ...ASYNC_IMAGE_UPSCALE_ENDPOINTS,
  [
    'POST',
    '/v1/videos/generations_async',
    'JSON / multipart',
    'Generate video from text, supported references, or first and last frames',
  ],
  ['POST', '/v1/videos/edits_async', 'JSON', 'Edit an existing video'],
  ['POST', '/v1/videos/extensions_async', 'JSON', 'Extend an existing video'],
  [
    'GET',
    '/v1/media/tasks_async/{task_id}',
    'JSON',
    'Check tasks and get results for image generation, image editing, or video',
  ],
  [
    'GET',
    '/v1/media/tasks_async/stats',
    'JSON',
    "Get today's combined image and video task statistics",
  ],
] as const

export type AsyncImageEndpoint = (typeof ASYNC_IMAGE_ENDPOINTS)[number]

export type MediaGuideExample = {
  code: string
  title: string
  description?: string
}

type MediaGuideSection = {
  id: string
  title: string
  endpoints?: readonly AsyncImageEndpoint[]
  paragraphs: string[]
  parameters?: [string, string][]
  examples: MediaGuideExample[]
}

function mediaRequestExample(
  base: string,
  path: string,
  key: string,
  body: Record<string, unknown>
): string {
  return [
    `curl -i -sS '${base}${path}' \\`,
    '  -H "Authorization: Bearer $API_KEY" \\',
    "  -H 'Content-Type: application/json' \\",
    `  -H 'Idempotency-Key: ${key}-001' \\`,
    `  --data '${JSON.stringify(body, null, 2)}'`,
  ].join('\n')
}

export function asyncImageGuide(
  base: string,
  t: (key: string) => string = (key) => key
): MediaGuideSection[] {
  return [
    {
      id: 'overview',
      title: t('Before you start'),
      paragraphs: [
        t(
          'Replace each YOUR_*_MODEL placeholder with an enabled model that supports the fields in that example. The gateway selects a compatible channel automatically. Example sizes and durations are not universal defaults.'
        ),
        t(
          'Use your gateway API key for submission and polling. Keep task_id and query_url: HTTP 202 means accepted, not completed. Poll with the same user and API key, at least 3 seconds apart.'
        ),
        t(
          'Examples use Bash. BASE_URL has no trailing /v1. In PowerShell, use curl.exe and a UTF-8 JSON file. Replace example media URLs with directly readable HTTPS files.'
        ),
      ],
      examples: [
        {
          title: t('Set your API key'),
          code: `export BASE_URL='${base}'\nexport API_KEY='YOUR_API_KEY'`,
        },
      ],
    },
    {
      id: 'unified-images',
      title: t('Image generation and editing'),
      paragraphs: [
        t(
          'Use generations_async for text-to-image and edits_async when changing a reference image. Both accept JSON and multipart. Edits require a reference image; a mask alone is insufficient.'
        ),
        t(
          'For JSON, image is a reference URL or Data URI; image_urls is an array. For local files, use multipart image=@reference.png and let curl set the boundary. Reference count, masks and geometry must be supported by the selected model.'
        ),
        t(
          'For the official OpenAI Images API, the gateway converts the requested dimensions to size. Supported pixel dimensions depend on the selected model.'
        ),
      ],
      parameters: [
        [
          'model / prompt',
          t('Required strings: an enabled model name and a nonempty prompt.'),
        ],
        [
          'n',
          t(
            'Optional integer, default 1, gateway range 1-128; the model may impose a lower limit.'
          ),
        ],
        [
          'size / resolution / aspect_ratio',
          `${t(
            'Use the resolutions enabled for the model and operation. For 8K, send resolution explicitly and set n to 1. Unsupported combinations return HTTP 400 before creating a task.'
          )} ${t('Each result at an additional resolution has a default download limit of 200 MiB.')}`,
        ],
        [
          'quality / background / response_format',
          t(
            'Optional model-specific settings. Asynchronous task results still use data[].url.'
          ),
        ],
      ],
      examples: [
        {
          title: t('Generate an image from text'),
          code: mediaRequestExample(
            base,
            '/v1/images/generations_async',
            'image-text',
            {
              model: 'YOUR_IMAGE_MODEL',
              prompt: 'An orange ball on a pale blue background',
              n: 1,
              size: '1024x1024',
            }
          ),
        },
        {
          title: t('Edit a reference image'),
          code: mediaRequestExample(
            base,
            '/v1/images/edits_async',
            'image-edit',
            {
              model: 'YOUR_IMAGE_EDIT_MODEL',
              prompt: 'Keep the subject and add a soft shadow',
              image: 'https://cdn.example/source.png',
              n: 1,
            }
          ),
        },
      ],
    },
    {
      id: 'banana-3-layering',
      title: t('Banana 3 image and SVG layers'),
      paragraphs: [
        t(
          'Layering is available on enabled gemini-nano-banana-3 routes for async generation or editing. Use n=1 and at most one reference image. SVG supports 1K, 2K and 4K. The default resolution is 1K, subject to route availability.'
        ),
        t(
          'For standard image generation, omit output_mode and layer_count. Other models continue to handle provider-specific parameters according to their own API rules.'
        ),
        t(
          'Layering requests use channels in the authorized pool that support the requested mode, operation, resolution and applicable layer count.'
        ),
        t(
          'For SVG, explicitly request 2K when using native 2K routes. Unsupported resolutions and layer counts return HTTP 400.'
        ),
        t(
          'Poll query_url as usual. Layered results include mime_type. SVG results also label each item as svg or preview. PNG layers are billed per delivered image. SVG is billed once based on its embedded raster layers. The preview is free by default and adds one unit when preview billing is enabled.'
        ),
      ],
      parameters: [
        [
          'output_mode',
          t(
            'Optional. Use standard (default), layers for separate image layers, or svg_layers for an SVG with a preview.'
          ),
        ],
        [
          'layer_count',
          t(
            'Only for layers. Target total image count including the background, from 2 to 8. Defaults to 4. Actual output may differ.'
          ),
        ],
      ],
      examples: [
        {
          title: t('Split a reference image into PNG layers'),
          code: mediaRequestExample(
            base,
            '/v1/images/edits_async',
            'banana-layers',
            {
              model: 'gemini-nano-banana-3',
              prompt:
                'Separate the background, subject and foreground into aligned layers.',
              image: 'https://cdn.example/source.jpg',
              resolution: '2K',
              aspect_ratio: '3:2',
              output_mode: 'layers',
              layer_count: 4,
            }
          ),
        },
        {
          title: t('Generate a layered SVG from text'),
          code: mediaRequestExample(
            base,
            '/v1/images/generations_async',
            'banana-svg',
            {
              model: 'gemini-nano-banana-3',
              prompt: 'A layered vector poster of a mountain landscape',
              resolution: '2K',
              output_mode: 'svg_layers',
            }
          ),
        },
      ],
    },
    {
      id: 'upscale',
      title: t('Image upscale'),
      endpoints: ASYNC_IMAGE_UPSCALE_ENDPOINTS,
      paragraphs: [
        t(
          'Choose an enabled upscale model and send one source image as a public HTTPS URL or a multipart file. Poll the returned query_url with the same API key.'
        ),
        t(
          'The workbench and API accept scales from 1.0 to 4.0 in steps of 0.1. The platform tries the image URL first and attempts to use a file in the same task if the remote download fails. If the task fails to read the image, upload the original file.'
        ),
        t(
          'For temporary errors, the fallback download makes up to three attempts.'
        ),
        t(
          'Pricing follows the model’s configured scale or output pixel tier. For a URL, pixel-based pricing may reserve the highest configured charge before settling against the delivered image.'
        ),
      ],
      examples: [],
    },
    {
      id: 'gif-svg',
      title: t('Image output options'),
      paragraphs: [
        t(
          'GIF and SVG output_format values and frame controls are supported by gpt-image-2.6-flare and gpt-image-2.6-sunburst. Banana 3 layered SVG uses output_mode instead.'
        ),
        t(
          'Add the options below to either image scenario only when the selected model supports them. PNG, WebP and JPEG support also depends on the model. n counts output images, not GIF frames.'
        ),
        t(
          'Depending on site settings, saved opaque still PNG results without a fixed output format may use a smaller JPEG at quality 90. Explicit output formats, model-defined formats, upscale results and direct upstream links follow their original format rules.'
        ),
        t(
          'Frame controls require output_format=gif. Invalid types, out-of-range values or frame controls with another format return HTTP 400. JSON requires integers, not quoted numbers or null.'
        ),
        t(
          'Frame values are requested settings. Actual GIF frame counts and delays can differ upstream; inspect the returned file when exact animation timing matters.'
        ),
      ],
      parameters: [
        [
          'output_format',
          t(
            'Optional string: png (default), webp, jpeg, gif or svg on the supported 2.6 models.'
          ),
        ],
        [
          'frame_count',
          t('GIF only: optional integer, 2-16 frames, default 9.'),
        ],
        [
          'frame_duration_ms',
          t(
            'GIF only: optional integer, 20-2000 milliseconds per frame, default 200.'
          ),
        ],
      ],
      examples: [],
    },
    {
      id: 'seedream-5-5',
      title: 'seedream-5.5',
      paragraphs: [
        t(
          'Use the existing image generation or editing endpoint with model=seedream-5.5. These limits apply when the route uses the Seedream 5.5 task profile. Availability depends on your account and site configuration.'
        ),
        t(
          'n must be 1. Use resolution 1K (default) or 2K and an aspect_ratio of 21:9, 2:1, 16:9, 3:2, 4:3, 1:1 (default), 3:4, 2:3, 9:16, 1:2 or 9:21.'
        ),
        t(
          'Optional background: opaque or transparent. Omit it for the upstream default (opaque). Transparent backgrounds support only 1:1, 3:4, 16:9, 4:3 and 9:16. Editing requires at least one reference image. If no channel can run the request, the gateway rejects it before creating a task.'
        ),
        t(
          'For OpenAI-compatible routes that accept pixel sizes, an explicit size sets the upstream dimensions. With resolution 4K and no size, the gateway uses the preset for aspect_ratio, defaulting to 1:1. An unsupported ratio returns an error. Actual output depends on the selected channel.'
        ),
      ],
      parameters: Object.entries(SEEDREAM_55_4K_SIZES),
      examples: [
        {
          title: t('Parameters'),
          code: JSON.stringify(
            {
              model: 'seedream-5.5',
              n: 1,
              resolution: '1K',
              aspect_ratio: '1:1',
              background: 'transparent',
            },
            null,
            2
          ),
        },
        {
          title: '4K',
          code: JSON.stringify(
            {
              model: 'seedream-5.5',
              prompt: 'A lighthouse at dusk',
              n: 1,
              resolution: '4K',
              aspect_ratio: '16:9',
            },
            null,
            2
          ),
        },
      ],
    },
    {
      id: 'video',
      title: t('Video generation scenarios'),
      paragraphs: [
        t(
          'Choose a model for the scenario first. Video examples use integer seconds; do not also send duration. Resolution, aspect ratio, audio and media references vary by model and are not interchangeable.'
        ),
        t(
          'Reference media guide content and motion; image and last_frame pin endpoints only on models with that capability. Send only supported reference kinds. Audio URLs, multiple references and paired frames are not available on every model.'
        ),
      ],
      examples: [
        {
          title: t('Generate a video from text'),
          description: t(
            'Replace the model placeholder with one that accepts 8 seconds, 720p and 16:9, or adjust those values to its capabilities.'
          ),
          code: mediaRequestExample(
            base,
            '/v1/videos/generations_async',
            'video-text',
            {
              model: 'YOUR_VIDEO_MODEL',
              prompt: 'A slow camera move over a quiet lake',
              seconds: 8,
              resolution: '720p',
              aspect_ratio: '16:9',
            }
          ),
        },
        {
          title: t('Generate a video with reference media'),
          description: t(
            'This example requires a model that accepts image, video and audio URL arrays together. Remove unsupported media types and follow any model-specific prompt reference rules.'
          ),
          code: mediaRequestExample(
            base,
            '/v1/videos/generations_async',
            'video-reference',
            {
              model: 'YOUR_VIDEO_REFERENCE_MODEL',
              prompt: 'Use the character, movement and sound in the references',
              seconds: 8,
              resolution: '720p',
              aspect_ratio: '16:9',
              reference_images: ['https://cdn.example/character.png'],
              reference_videos: ['https://cdn.example/motion.mp4'],
              reference_audios: ['https://cdn.example/voice.mp3'],
            }
          ),
        },
        {
          title: t('Generate a video between first and last frames'),
          description: t(
            'Use a model with paired-frame support. image and last_frame are frame URLs. Add an aspect ratio only if that model requires it; do not assume ordinary references pin frames.'
          ),
          code: mediaRequestExample(
            base,
            '/v1/videos/generations_async',
            'video-keyframes',
            {
              model: 'YOUR_VIDEO_KEYFRAME_MODEL',
              prompt: 'Make a smooth transition between the two frames',
              seconds: 8,
              resolution: '720p',
              image: 'https://cdn.example/first.png',
              last_frame: 'https://cdn.example/last.png',
            }
          ),
        },
      ],
    },
    {
      id: 'video-edit',
      title: t('Video editing and extension'),
      paragraphs: [
        t(
          'These operations require models with the matching editing or extension capability. Source duration, geometry and supported directions are model-specific. video_input is a billing field, not a client media object.'
        ),
      ],
      examples: [
        {
          title: t('Edit an existing video'),
          description: t(
            'Supply a directly readable source video URL. Omit generation duration and geometry when the model inherits them from the source.'
          ),
          code: mediaRequestExample(
            base,
            '/v1/videos/edits_async',
            'video-edit',
            {
              model: 'YOUR_VIDEO_EDIT_MODEL',
              prompt: 'Change the sky to a warm sunset',
              video: 'https://cdn.example/source.mp4',
            }
          ),
        },
        {
          title: t('Extend an existing video'),
          description: t(
            'This example requires 6-second backward extension support. seconds is the added duration; adjust the direction and duration to the selected model.'
          ),
          code: mediaRequestExample(
            base,
            '/v1/videos/extensions_async',
            'video-extend',
            {
              model: 'YOUR_VIDEO_EXTEND_MODEL',
              prompt: 'Continue the camera movement',
              video: 'https://cdn.example/source.mp4',
              seconds: 6,
              extension_direction: 'backward',
            }
          ),
        },
      ],
    },
    {
      id: 'query',
      title: t('Poll and download results'),
      paragraphs: [
        t(
          'Poll query_url with the submitting API key. Stages are queued, generating, saving, completed and failed. Download data[].url after stage=completed and status=succeeded, provided result_expired is not true and data is available.'
        ),
        t(
          'For images, the unified media query returns storage_status=succeeded for both locally saved images and upstream links once all results are ready and billing is complete. Public image queries omit result_source. Keep polling during saving and settlement.'
        ),
        t(
          'If the service retries a confirmed image generation failure, the same task may return to queued or generating. Keep polling its original query_url until the task finishes.'
        ),
        t(
          'Local image and video links use /v1/media/files/. Image results may instead use configured image-host links or eligible upstream links, selected independently for each image. Use each complete returned URL and allow redirects. Expired results may retain a successful task status while returning empty data.'
        ),
        t(
          'Some channels deliver upstream links after settlement without storing files here. Upstream links follow the provider retention and access rules. Save the files you need promptly.'
        ),
        t(
          'This also applies when an upstream image request finishes synchronously and returns URLs. Standard non-streaming image endpoints return data[].url in the same response.'
        ),
        t(
          'Image result entries provide a URL; video entries may include content_type, byte_size and other metadata. Do not require video-only fields on image responses.'
        ),
      ],
      examples: [
        {
          title: t('Poll a task'),
          code: `curl -sS '${base}/v1/media/tasks_async/YOUR_TASK_ID' \\\n  -H "Authorization: Bearer $API_KEY"`,
        },
        {
          title: t('Accepted task response'),
          code: JSON.stringify(
            {
              task_id: 'asyncimg_example',
              query_url: `${base}/v1/media/tasks_async/asyncimg_example`,
            },
            null,
            2
          ),
        },
        {
          title: t('Completed image response'),
          code: JSON.stringify(
            {
              task_id: 'asyncimg_example',
              media_type: 'image',
              stage: 'completed',
              status: 'succeeded',
              storage_status: 'succeeded',
              data: [
                {
                  url: `${base}/v1/media/files/img_0123456789abcdef0123456789abcdef.svg`,
                },
                {
                  url: 'https://images.example.com/i/example.png',
                },
              ],
            },
            null,
            2
          ),
        },
      ],
    },
    {
      id: 'statistics',
      title: t('Usage statistics'),
      paragraphs: [
        t(
          'Statistics cover the authenticated user across all API keys and workbench tasks. Today means tasks created today, not tasks completed today. Retryable storage or billing failures can be counted as failed.'
        ),
        t(
          'Use /v1/images/tasks_async/stats for images, /v1/videos/tasks_async/stats for videos, or /v1/media/tasks_async/stats for both. Balance and quota-derived amounts use the deployment quota unit, not a guaranteed USD amount.'
        ),
      ],
      examples: [
        {
          title: t('Query combined statistics'),
          code: `curl -sS '${base}/v1/media/tasks_async/stats' \\\n  -H "Authorization: Bearer $API_KEY"`,
        },
      ],
    },
    {
      id: 'errors',
      title: t('Errors and safe retries'),
      paragraphs: [
        t(
          'Use a new Idempotency-Key for each operation and reuse it only for the same request. Image JSON and multipart retries require identical raw bytes; a regenerated multipart boundary can cause a 409 conflict.'
        ),
        t(
          'HTTP 400 means invalid input or unsupported capabilities; 401/403 means access denied, 404 includes task isolation, 409 is an idempotency conflict, 413 is oversized input and 503 means a required service is unavailable.'
        ),
        t(
          'A failed task is different from an HTTP submission error. Image tasks have public codes 601-613; video errors follow their own contract. Execution uncertainty may appear as status=failed. Keep the task ID and recover existing storage instead of generating again.'
        ),
      ],
      examples: [],
    },
    {
      id: 'compatibility',
      title: t('Existing client compatibility'),
      paragraphs: [
        t(
          'Existing /v1/images/generations_oa, /v1/images/edits_oa, /v1/chat/completions_gm and /v1/images/generations_sc remain available with their original request and query envelopes. The unified examples above do not change those contracts.'
        ),
        t(
          'Legacy image clients retain /v1/images/tasks_async/{task_id} and /v1/tasks_sc/{task_id}. Existing video editing and extension routes without _async use their original task query flow. New integrations should use the scenario routes above.'
        ),
      ],
      examples: [],
    },
  ]
}
