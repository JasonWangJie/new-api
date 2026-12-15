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
import { useQuery } from '@tanstack/react-query'
import { ArrowUpRight, Ban, Braces, ChevronDown } from 'lucide-react'
import { useState, type ReactNode } from 'react'
import { useTranslation } from 'react-i18next'

import { CopyButton } from '@/components/copy-button'
import { StaticDataTable } from '@/components/data-table'
import { Dialog } from '@/components/dialog'
import { EmptyState } from '@/components/empty-state'
import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import {
  Collapsible,
  CollapsibleContent,
  CollapsibleTrigger,
} from '@/components/ui/collapsible'
import { formatTimestampToDate } from '@/lib/format'
import { ArtifactMedia } from '@/features/usage-logs/components/task-artifacts'
import { cn } from '@/lib/utils'

import {
  getImageTask,
  getImageRetainedRequest,
  imageBlob,
  imageRequest,
} from '../api'
import { useMediaRetentionClock } from '../hooks/use-media-retention-clock'
import {
  imageLabel,
  imageTimelineDotClass,
  imageTimelineLabel,
} from '../lib/image-labels'
import { terminalImageStatus } from '../lib/image-request'
import { imageDetailHeaderClass } from '../lib/image-visuals'
import {
  formatImageTaskElapsedTime,
  imageTaskCost,
  imageTaskSpecifications,
  imageTaskIssue,
  imageTaskCanResume,
  imageTaskVideoReconciliation,
  imageTaskCanTerminate,
  imageTaskResultExpired,
  imageTaskUpstreamProgress,
  imageTaskRequiresTerminationConfirmation,
  imageTaskTerminationLabel,
} from '../lib/task-presentation'
import { CreateRetryRuleFromError } from '../retry-policy/create-from-error'
import { ACTION_LABELS } from '../retry-policy/policy'
import type { RetryAction } from '../retry-policy/types'
import type { ImageRetryDecision, ImageTask } from '../types'
import {
  ImagePlatformBadge,
  ImageRequestTypeBadge,
  ImageStatusBadge,
} from './image-badges'
import { ImageResults } from './image-results'
import { ImageTaskNotice } from './image-task-notice'
import { MediaTaskRetest } from './media-task-retest'
import { VideoResults } from './video-results'

function TaskDetailFields(props: {
  items: { label: string; value: ReactNode }[]
  className?: string
}) {
  return (
    <dl
      className={cn(
        'grid grid-cols-2 gap-x-6 gap-y-5 text-sm md:grid-cols-4',
        props.className
      )}
    >
      {props.items.map((item) => (
        <div key={item.label} className='min-w-0 space-y-1.5'>
          <dt className='text-muted-foreground text-xs'>{item.label}</dt>
          <dd className='font-medium [overflow-wrap:anywhere] break-words'>
            {item.value || '—'}
          </dd>
        </div>
      ))}
    </dl>
  )
}

function DetailSection(props: {
  title: string
  accentClassName?: string
  children: ReactNode
  action?: ReactNode
}) {
  return (
    <section
      className={cn(
        'bg-card/70 space-y-4 rounded-xl border p-4 shadow-sm',
        props.accentClassName
      )}
    >
      <div className='flex flex-wrap items-center justify-between gap-3'>
        <h3 className='text-sm font-semibold'>{props.title}</h3>
        {props.action}
      </div>
      {props.children}
    </section>
  )
}

function RetryDecisionFields({ decision }: { decision: ImageRetryDecision }) {
  const { t } = useTranslation()
  return (
    <TaskDetailFields
      items={[
        ...(decision.policy
          ? [
              {
                label: t('Matched rule'),
                value: decision.policy.rule_id || t('Built-in policy'),
              },
              { label: t('Version'), value: String(decision.policy.revision) },
              {
                label: t('Requested action'),
                value: t(
                  ACTION_LABELS[
                    decision.policy.requested_action as RetryAction
                  ] ??
                    decision.policy.requested_action ??
                    '—'
                ),
              },
              {
                label: t('Blocking reason'),
                value: decision.policy.blocked_reason || '—',
              },
            ]
          : []),
        { label: t('Retry decision'), value: t(imageLabel(decision.action)) },
        { label: t('Decision reason'), value: t(imageLabel(decision.reason)) },
        {
          label: t('Retry budget'),
          value:
            decision.limit > 0 ? `${decision.used} / ${decision.limit}` : '—',
        },
        {
          label: t('Total retries'),
          value:
            decision.total_limit > 0
              ? `${decision.total_used} / ${decision.total_limit}`
              : String(decision.total_used),
        },
        {
          label: t('Next retry'),
          value: formatTimestampToDate(decision.next_attempt_at || 0),
        },
        {
          label: t('Execution deadline'),
          value: formatTimestampToDate(decision.deadline || 0),
        },
      ]}
    />
  )
}

function RetainedImageRequestContent(props: { id: string; userId: number }) {
  const { t } = useTranslation()
  const request = useQuery({
    queryKey: ['image-retained-request', props.userId, props.id],
    queryFn: ({ signal }) => getImageRetainedRequest(props.id, signal),
    gcTime: 0,
    staleTime: 0,
    retry: false,
    refetchOnWindowFocus: false,
    meta: { errorToast: false },
  })
  if (request.isPending) {
    return <LoadingState className='min-h-24' size='sm' />
  }
  if (request.isError) {
    return (
      <ErrorState
        className='min-h-24'
        description={request.error.message}
        onRetry={() => void request.refetch()}
      />
    )
  }
  const { prompt, ...diagnostics } = request.data.request
  return (
    <>
      <div className='flex items-center justify-between gap-2'>
        <h4 className='text-sm font-medium'>{t('Full prompt')}</h4>
        <CopyButton value={prompt} variant='outline' size='sm'>
          {t('Copy')}
        </CopyButton>
      </div>
      <pre
        className='bg-muted max-h-80 overflow-auto rounded-md p-3 text-sm break-words whitespace-pre-wrap'
        aria-label={t('Full prompt')}
        tabIndex={0}
      >
        {prompt}
      </pre>
      <pre
        className='bg-muted max-h-48 overflow-auto rounded-md p-3 text-xs break-words whitespace-pre-wrap'
        aria-label={t('Retained request diagnostics')}
      >
        {JSON.stringify(diagnostics, null, 2)}
      </pre>
    </>
  )
}

function RetainedImageRequest(props: {
  id: string
  until: number
  userId: number
  expired: boolean
}) {
  const { t } = useTranslation()
  const [open, setOpen] = useState(false)
  const visible = open && !props.expired
  return (
    <Collapsible
      open={visible}
      onOpenChange={setOpen}
      className='overflow-hidden rounded-lg border'
    >
      <CollapsibleTrigger
        disabled={props.expired}
        render={
          <Button
            variant='ghost'
            className='w-full justify-start rounded-none px-4'
          />
        }
      >
        <ChevronDown className='size-4' aria-hidden />
        {t('View full prompt')}
      </CollapsibleTrigger>
      <CollapsibleContent>
        {visible && (
          <div className='space-y-3 border-t p-4'>
            <RetainedImageRequestContent id={props.id} userId={props.userId} />
          </div>
        )}
      </CollapsibleContent>
      <p className='text-muted-foreground px-4 pb-3 text-xs'>
        {props.expired
          ? t('Retained request expired')
          : t(
              'Encrypted retention ends at {{time}}. The diagnostic view masks credentials and omits image data.',
              { time: formatTimestampToDate(props.until) }
            )}
      </p>
    </Collapsible>
  )
}

export function ImageTaskDetails(props: {
  id: string
  admin: boolean
  userId: number
  onClose: () => void
  onRetestAccepted?: (taskId: string) => void
  canManage: boolean
  onManage: (
    action: 'resume' | 'terminate',
    confirmUpstreamChecked?: boolean,
    confirmQuotaReconciled?: boolean,
    checkExistingVideo?: boolean
  ) => void
}) {
  const { t } = useTranslation()
  const [requestParametersOpen, setRequestParametersOpen] = useState(false)
  const task = useQuery({
    queryKey: ['image-task-details', props.userId, props.admin, props.id],
    queryFn: ({ signal }) => getImageTask(props.admin, props.id, signal),
    staleTime: 10_000,
    refetchInterval: (query) =>
      query.state.data &&
      terminalImageStatus(
        query.state.data.task.status,
        query.state.data.task.next_attempt_at
      )
        ? false
        : 5000,
  })
  const data = task.data?.task
  const cost = data ? imageTaskCost(data) : null
  const now = useMediaRetentionClock(data ? [data] : undefined, [
    data?.request_retain_until,
    data?.retest_retain_until,
  ])
  const resultExpired = data ? imageTaskResultExpired(data, now) : false
  const results = task.data?.results || []
  const images = useQuery({
    queryKey: [
      'image-task-detail-results',
      props.userId,
      props.admin,
      props.id,
      results
        .map(
          (result) =>
            `${result.image_index}:${result.url || result.view_url}:${!!result.authenticated}`
        )
        .join('|'),
    ],
    queryFn: async ({ signal }) =>
      Promise.all(
        results.map(async (result) => {
          const url =
            result.url ||
            (
              await imageRequest<{ url: string }>(
                result.view_url,
                'GET',
                undefined,
                signal
              )
            ).url
          return {
            id: String(result.image_index),
            url,
            blob: result.authenticated
              ? await imageBlob(url, signal, true)
              : undefined,
            direct: result.source === 'upstream' && !result.authenticated,
            description:
              result.source === 'upstream'
                ? t('Upstream link')
                : `${result.width} × ${result.height} · ${(result.byte_size / 1048576).toFixed(2)} MiB`,
          }
        })
      ),
    enabled:
      !resultExpired &&
      results.length > 0 &&
      data?.media_type !== 'video' &&
      data?.media_type !== 'audio',
    staleTime: 60_000,
  })
  const isVideo = data?.media_type === 'video'
  let references: NonNullable<ImageTask['reference_media']> = isVideo
    ? (data.reference_media || []).filter((reference) =>
        /^https?:\/\//i.test(reference.url)
      )
    : []
  if (
    !isVideo &&
    data?.media_type !== 'audio' &&
    props.admin &&
    data?.reference_urls
  ) {
    try {
      const parsed: unknown = JSON.parse(data.reference_urls)
      if (Array.isArray(parsed)) {
        references = [
          ...new Set(
            parsed.filter((value): value is string => typeof value === 'string')
          ),
        ].map((url) => ({ type: 'image', url }))
      }
    } catch {
      references = []
    }
  }
  const copyableReferenceUrls = references
    .filter((reference) => /^https?:\/\//i.test(reference.url))
    .map((reference) => reference.url)
  const requestParameters =
    requestParametersOpen && data?.request_parameters
      ? JSON.stringify(data.request_parameters, null, 2)
      : ''
  const attempts = props.admin ? data?.attempt_history || [] : []
  const issue = data ? imageTaskIssue(data) : null
  const videoReconciliation = data
    ? imageTaskVideoReconciliation(data)
    : undefined
  const upstreamProgress = data ? imageTaskUpstreamProgress(data) : null
  const canResume = Boolean(
    data && imageTaskCanResume(data, props.admin, props.canManage, now)
  )
  const canTerminate = Boolean(
    data &&
    imageTaskCanTerminate(data, now) &&
    (props.canManage ||
      (!props.admin && data.media_type === 'video' && !videoReconciliation))
  )
  const showRetest =
    props.admin &&
    props.canManage &&
    (data?.can_retest ||
      data?.retest_unavailable_reason === 'request_expired' ||
      data?.retest_unavailable_reason === 'request_unavailable')
  let generatedResultsTitle = 'Generated images'
  if (data?.media_type === 'video') generatedResultsTitle = 'Generated videos'
  if (data?.media_type === 'audio') generatedResultsTitle = 'Generated audio'
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) props.onClose()
      }}
      title={t('Media task details')}
      description={t(
        'Task timing, request specifications and generated results.'
      )}
      contentClassName='sm:max-w-6xl'
      headerClassName='border-b pb-4'
      descriptionClassName='sr-only'
      bodyClassName='space-y-6'
    >
      {task.isLoading && <p role='status'>{t('Loading...')}</p>}
      {task.isError && (
        <p role='alert' className='text-destructive'>
          {task.error.message}
        </p>
      )}
      {data && task.data && (
        <>
          <section
            className={cn(
              'space-y-4 rounded-xl border bg-gradient-to-br p-4 shadow-sm',
              imageDetailHeaderClass(data.status)
            )}
          >
            <div className='flex flex-wrap items-center justify-between gap-3'>
              <div className='flex flex-wrap items-center gap-2'>
                <ImageStatusBadge
                  status={data.status}
                  errorCode={
                    issue && !issue.pendingAction ? data.error_code : undefined
                  }
                  pendingAction={issue?.pendingAction}
                  resultExpired={resultExpired}
                />
                {props.admin && (
                  <ImagePlatformBadge
                    platform={data.provider || data.platform}
                  />
                )}
                <ImageRequestTypeBadge requestType={data.request_type} />
              </div>
              {(canResume || canTerminate || showRetest) && (
                <div className='flex flex-wrap gap-2'>
                  {showRetest && props.onRetestAccepted && (
                    <MediaTaskRetest
                      task={data}
                      userId={props.userId}
                      now={now}
                      onAccepted={props.onRetestAccepted}
                    />
                  )}
                  {canResume && (
                    <Button
                      size='sm'
                      variant='outline'
                      onClick={() => {
                        if (videoReconciliation) {
                          props.onManage('resume', undefined, undefined, true)
                        } else if (
                          data.error_code === 'billing_quota_uncertain'
                        ) {
                          props.onManage('resume', undefined, true)
                        } else {
                          props.onManage('resume')
                        }
                      }}
                    >
                      {videoReconciliation
                        ? t('Check existing video task')
                        : t('Resume')}
                    </Button>
                  )}
                  {canTerminate && (
                    <Button
                      size='sm'
                      variant='destructive'
                      onClick={() => {
                        if (isVideo) {
                          props.onManage(
                            'terminate',
                            true,
                            data.termination_requires_quota_reconciliation
                              ? true
                              : undefined,
                            true
                          )
                          return
                        }
                        if (data.termination_requires_quota_reconciliation) {
                          props.onManage('terminate', true, true)
                          return
                        }
                        props.onManage(
                          'terminate',
                          imageTaskRequiresTerminationConfirmation(data)
                        )
                      }}
                    >
                      <Ban className='size-3.5' aria-hidden />
                      {t(imageTaskTerminationLabel(data))}
                    </Button>
                  )}
                </div>
              )}
            </div>
            <div className='flex min-w-0 items-center gap-2'>
              <p className='min-w-0 font-mono text-xs font-semibold break-all'>
                {props.id}
              </p>
              <CopyButton
                value={props.id}
                tooltip={t('Copy Task ID')}
                className='size-8 shrink-0'
              />
            </div>
            {props.admin && data.upstream_task_id ? (
              <TaskDetailFields
                className='grid-cols-1 md:grid-cols-1'
                items={[
                  {
                    label: t('Upstream Task ID'),
                    value: (
                      <div className='flex min-w-0 items-center gap-2'>
                        <span className='min-w-0 font-mono text-xs break-all'>
                          {data.upstream_task_id}
                        </span>
                        <CopyButton
                          value={data.upstream_task_id}
                          tooltip={t('Copy Task ID')}
                          className='size-8 shrink-0'
                        />
                      </div>
                    ),
                  },
                ]}
              />
            ) : null}
            {upstreamProgress !== null && (
              <p className='text-muted-foreground text-xs wrap-anywhere tabular-nums'>
                {t('Upstream progress')} {upstreamProgress}%
              </p>
            )}
            {isVideo && (
              <dl className='bg-background/70 inline-flex flex-wrap items-center gap-x-3 gap-y-1 rounded-lg border px-3 py-2 text-xs'>
                <dt className='text-muted-foreground'>
                  {t('Requested duration')}
                </dt>
                <dd className='font-semibold tabular-nums'>
                  {data.requested_seconds != null
                    ? t('{{seconds}}s', { seconds: data.requested_seconds })
                    : '—'}
                </dd>
                <dt className='text-muted-foreground'>{t('Resolution')}</dt>
                <dd className='font-semibold tabular-nums'>
                  {data.requested_resolution || data.requested_size || '—'}
                </dd>
              </dl>
            )}
            {data.prompt_summary && (
              <p className='text-muted-foreground text-sm break-words whitespace-pre-wrap'>
                {data.prompt_summary}
              </p>
            )}
            {props.admin &&
              data.retained_request_available &&
              !!data.request_retain_until && (
                <RetainedImageRequest
                  id={props.id}
                  until={data.request_retain_until}
                  userId={props.userId}
                  expired={data.request_retain_until <= now}
                />
              )}
            <ImageTaskNotice task={data} diagnostics />
            {references.length > 0 && (
              <div className='space-y-2'>
                <div className='flex items-center justify-between gap-2'>
                  <h3 className='text-muted-foreground text-xs font-medium'>
                    {isVideo ? t('Reference media') : t('Reference images')}
                  </h3>
                  {copyableReferenceUrls.length > 0 && (
                    <CopyButton
                      value={copyableReferenceUrls.join('\n')}
                      size='sm'
                      variant='outline'
                      className='h-7 gap-1.5 px-2 text-xs'
                      tooltip={
                        isVideo
                          ? t('Copy all reference media URLs')
                          : t('Copy all reference image URLs')
                      }
                      aria-label={
                        isVideo
                          ? t('Copy all reference media URLs')
                          : t('Copy all reference image URLs')
                      }
                    >
                      {t('Copy All')}
                    </CopyButton>
                  )}
                </div>
                <p className='text-muted-foreground text-xs'>
                  {isVideo
                    ? t(
                        'Click a URL to copy it. Open the reference in a new tab using the button on the right.'
                      )
                    : t(
                        'Click the URL to copy it. Use the button on the right to open the reference image in a new tab.'
                      )}
                </p>
                {references.map((reference, index) => {
                  const url = reference.url
                  let label = t('Reference image {{index}}', {
                    index: index + 1,
                  })
                  if (reference.type === 'video') {
                    label = t('Reference video {{index}}', { index: index + 1 })
                  } else if (reference.type === 'audio') {
                    label = t('Reference audio {{index}}', { index: index + 1 })
                  }
                  if (!/^https?:\/\//i.test(url)) {
                    return (
                      <p key={url} className='text-muted-foreground text-xs'>
                        {label} · {t('Embedded image')}
                      </p>
                    )
                  }
                  return (
                    <div
                      key={`${reference.type}:${url}`}
                      className='bg-background/70 flex min-h-10 max-w-3xl items-center gap-2 rounded-md border px-3 py-1 text-xs'
                    >
                      <span className='text-primary shrink-0'>{label}</span>
                      <CopyButton
                        value={url}
                        size='sm'
                        className='h-8 min-w-0 flex-1 justify-start px-1 font-mono text-xs font-normal'
                        iconClassName='size-3 shrink-0'
                        aria-label={`${t('Copy URL')} · ${label}`}
                      >
                        <span className='truncate' title={url}>
                          {url}
                        </span>
                      </CopyButton>
                      <Button
                        type='button'
                        size='icon'
                        variant='ghost'
                        className='size-8 shrink-0'
                        aria-label={`${t('Open in new tab')} · ${label}`}
                        onClick={() =>
                          window.open(url, '_blank', 'noopener,noreferrer')
                        }
                      >
                        <ArrowUpRight className='size-4' aria-hidden />
                      </Button>
                    </div>
                  )
                })}
              </div>
            )}
          </section>
          {props.admin && data.error_message && (
            <CreateRetryRuleFromError
              source={{
                task_id: data.task_id,
                fact: {
                  media_type: data.media_type || 'image',
                  provider: data.provider || data.platform,
                  model: data.model,
                  channel_id: data.channel_id,
                  stage: data.error_stage || data.stage || 'submit',
                  error_code: data.error_code,
                  message: data.error_message,
                },
              }}
            />
          )}
          {data.media_retry_decision && !data.retry_decision?.policy && (
            <DetailSection title={t('Retry decision')}>
              <TaskDetailFields
                items={[
                  {
                    label: t('Matched rule'),
                    value:
                      data.media_retry_decision.rule_id || t('Built-in policy'),
                  },
                  {
                    label: t('Version'),
                    value: String(data.media_retry_decision.revision),
                  },
                  {
                    label: t('Actual action'),
                    value: t(
                      ACTION_LABELS[
                        data.media_retry_decision.action as RetryAction
                      ] ?? data.media_retry_decision.action
                    ),
                  },
                  {
                    label: t('Blocking reason'),
                    value: data.media_retry_decision.blocked_reason || '—',
                  },
                ]}
              />
            </DetailSection>
          )}
          {data.retry_decision && (
            <DetailSection
              title={t('Retry decision')}
              accentClassName='border-l-4 border-l-amber-500/70'
            >
              <RetryDecisionFields decision={data.retry_decision} />
            </DetailSection>
          )}
          <DetailSection
            title={t('Task time')}
            accentClassName='border-l-4 border-l-cyan-500/70'
          >
            <TaskDetailFields
              className='xl:grid-cols-6'
              items={[
                {
                  label: t('Submitted at'),
                  value: formatTimestampToDate(data.created_at),
                },
                {
                  label: t('Started at'),
                  value: formatTimestampToDate(data.started_at),
                },
                {
                  label: t('Finished at'),
                  value: formatTimestampToDate(data.finished_at),
                },
                {
                  label: t('Time spent'),
                  value: formatImageTaskElapsedTime(data),
                },
                {
                  label: t('Actual cost'),
                  value:
                    cost !== null ? (
                      <span
                        className={
                          data.billing_status === 'refunded'
                            ? 'text-destructive line-through'
                            : 'text-emerald-700 dark:text-emerald-400'
                        }
                      >
                        {`$${cost.toFixed(6).replace(/0+$/, '').replace(/\.$/, '')}`}
                      </span>
                    ) : (
                      '—'
                    ),
                },
                { label: t('Retries'), value: String(data.retry_count) },
              ]}
            />
          </DetailSection>
          <DetailSection
            title={t('Request and billing')}
            accentClassName='border-l-4 border-l-violet-500/70'
            action={
              isVideo && (
                <Button
                  size='sm'
                  variant='outline'
                  className='h-auto shrink-0 gap-1.5 px-2 py-1.5 text-xs'
                  disabled={!data.request_parameters}
                  onClick={() => setRequestParametersOpen(true)}
                >
                  <Braces className='size-3.5' aria-hidden />
                  {t('View request parameters')}
                </Button>
              )
            }
          >
            {isVideo && !data.request_parameters && (
              <p className='text-muted-foreground text-xs'>
                {t(
                  'Original request parameters are unavailable for this task.'
                )}
              </p>
            )}
            <TaskDetailFields
              items={[
                {
                  label: t('Model'),
                  value: (
                    <span className='font-mono text-xs'>{data.model}</span>
                  ),
                },
                { label: t('Protocol'), value: t(imageLabel(data.protocol)) },
                {
                  label: t('Requested / actual size'),
                  value: imageTaskSpecifications(data),
                },
                { label: t('Aspect ratio'), value: data.aspect_ratio },
                {
                  label: t('Images'),
                  value: `${data.result_count} / ${data.image_count}`,
                },
                {
                  label: t('Billing status'),
                  value: t(imageLabel(data.billing_status)),
                },
                {
                  label: t('Storage provider'),
                  value: data.storage_providers?.join(', ') || t('Not stored'),
                },
                {
                  label: t('Expires at'),
                  value: formatTimestampToDate(data.expires_at),
                },
              ]}
            />
          </DetailSection>
          {isVideo && requestParametersOpen && data.request_parameters && (
            <Dialog
              open
              onOpenChange={setRequestParametersOpen}
              title={t('Original request parameters')}
              description={t('Credentials and embedded media are hidden.')}
              contentClassName='sm:max-w-3xl'
              footer={
                <>
                  <CopyButton
                    value={requestParameters}
                    size='sm'
                    variant='outline'
                    aria-label={t('Copy request parameters')}
                  >
                    {t('Copy')}
                  </CopyButton>
                  <Button
                    size='sm'
                    onClick={() => setRequestParametersOpen(false)}
                  >
                    {t('Close')}
                  </Button>
                </>
              }
            >
              <pre
                className='bg-muted/70 max-h-[60vh] overflow-auto rounded-lg border p-4 font-mono text-xs leading-relaxed [overflow-wrap:anywhere] whitespace-pre-wrap'
                aria-label={t('Original request parameters')}
                tabIndex={0}
              >
                {requestParameters}
              </pre>
            </Dialog>
          )}
          <DetailSection
            title={t('Scheduling context')}
            accentClassName='border-l-4 border-l-sky-500/70'
          >
            <TaskDetailFields
              items={[
                ...(props.admin
                  ? [
                      {
                        label: t('User'),
                        value: data.user_name || t('User unavailable'),
                      },
                    ]
                  : []),
                {
                  label: t('API Key'),
                  value: data.api_key_name || t('Key unavailable'),
                },
                { label: t('Group'), value: data.group },
                ...(props.admin
                  ? [
                      {
                        label: t('Channel'),
                        value:
                          data.channel_name ||
                          (data.channel_id
                            ? t('Channel unavailable')
                            : t('Not selected')),
                      },
                    ]
                  : []),
              ]}
            />
          </DetailSection>
          {props.admin && (
            <DetailSection
              title={t('Account attempts and reconciliation')}
              accentClassName='border-l-4 border-l-orange-500/70'
              action={
                <Badge variant='outline'>
                  {data.reconciliation_status
                    ? t(imageLabel(data.reconciliation_status))
                    : '—'}
                </Badge>
              }
            >
              <TaskDetailFields
                items={[
                  { label: t('Attempts'), value: String(attempts.length) },
                  {
                    label: t('Reconciliation status'),
                    value: data.reconciliation_status
                      ? t(imageLabel(data.reconciliation_status))
                      : '—',
                  },
                  {
                    label: t('Next retry'),
                    value: formatTimestampToDate(data.next_attempt_at),
                  },
                ]}
              />
              {data.attempt_history_unavailable && (
                <p role='alert' className='text-muted-foreground text-xs'>
                  {t('Attempt history is unavailable for this task.')}
                </p>
              )}
              {attempts.length > 0 && (
                <Collapsible
                  defaultOpen={false}
                  className='overflow-hidden rounded-lg border'
                >
                  <CollapsibleTrigger
                    render={
                      <Button
                        variant='ghost'
                        className='h-12 w-full justify-start rounded-none px-4'
                      />
                    }
                  >
                    <ChevronDown className='size-4' aria-hidden />
                    {t('Attempt history')} ({attempts.length})
                  </CollapsibleTrigger>
                  <CollapsibleContent>
                    <StaticDataTable
                      className='rounded-none border-x-0 border-b-0'
                      tableClassName='text-xs'
                      data={attempts}
                      getRowKey={(_item, index) => index}
                      columns={[
                        {
                          id: 'started_at',
                          header: t('Started at'),
                          cell: (attempt) =>
                            formatTimestampToDate(attempt.started_at),
                        },
                        {
                          id: 'finished_at',
                          header: t('Finished at'),
                          cell: (attempt) =>
                            formatTimestampToDate(attempt.finished_at),
                        },
                        {
                          id: 'status',
                          header: t('Status'),
                          cell: (attempt) => {
                            let status = t('Not selected')
                            let succeeded = Boolean(
                              attempt.finished_at && !attempt.error_code
                            )
                            let failed = Boolean(attempt.error_code)
                            if (attempt.status) {
                              status = t(imageLabel(attempt.status))
                              if (attempt.status === 'accepted') {
                                status = t('Upstream task already accepted')
                              }
                              succeeded = attempt.status === 'succeeded'
                              failed =
                                attempt.status === 'failed' ||
                                attempt.status === 'execution_unknown'
                            } else {
                              if (attempt.started_at) status = t('Selected')
                              if (attempt.dispatched) status = t('Processing')
                              if (attempt.finished_at) {
                                status = t(
                                  attempt.error_code ? 'Failed' : 'Succeeded'
                                )
                              }
                            }
                            return (
                              <Badge
                                variant={failed ? 'warning' : 'outline'}
                                className={
                                  succeeded
                                    ? 'border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:text-emerald-400'
                                    : undefined
                                }
                              >
                                {status}
                              </Badge>
                            )
                          },
                        },
                        {
                          id: 'channel',
                          header: t('Channel'),
                          cell: (attempt) => (
                            <div className='min-w-32'>
                              <p>
                                {attempt.channel_name ||
                                  t('Channel unavailable')}
                              </p>
                              <p className='text-muted-foreground'>
                                {attempt.key_index != null &&
                                attempt.key_index >= 0
                                  ? t('Account slot {{index}}', {
                                      index: attempt.key_index + 1,
                                    })
                                  : t('Unknown')}
                              </p>
                            </div>
                          ),
                        },
                        {
                          id: 'error_code',
                          header: t('Error code'),
                          cell: (attempt) => attempt.error_code || '—',
                        },
                        {
                          id: 'error_message',
                          header: t('Failure reason'),
                          cell: (attempt) => (
                            <div className='max-w-96 min-w-48 space-y-1 wrap-anywhere whitespace-normal'>
                              {attempt.http_status ? (
                                <p>
                                  {t('HTTP status')}: {attempt.http_status}
                                </p>
                              ) : null}
                              <p className='whitespace-pre-wrap'>
                                {attempt.error_message || '—'}
                              </p>
                              {attempt.error_message && (
                                <CreateRetryRuleFromError
                                  source={{
                                    fact: {
                                      media_type: data.media_type || 'image',
                                      provider: data.provider || data.platform,
                                      model: data.model,
                                      channel_id: attempt.channel_id,
                                      stage:
                                        attempt.retry_decision?.stage ||
                                        'submit',
                                      http_status: attempt.http_status,
                                      message: attempt.error_message,
                                    },
                                  }}
                                />
                              )}
                            </div>
                          ),
                        },
                        {
                          id: 'reference_mode',
                          header: t('Reference transport'),
                          cell: (attempt) => (
                            <div>
                              <p>{t(imageLabel(attempt.reference_mode))}</p>
                              {attempt.reference_transport_used && (
                                <p className='text-muted-foreground'>
                                  {t(
                                    imageLabel(attempt.reference_transport_used)
                                  )}
                                </p>
                              )}
                              {attempt.local_reference_attempts?.length ? (
                                <ol className='mt-2 min-w-52 space-y-2 whitespace-normal'>
                                  {attempt.local_reference_attempts.map(
                                    (download, index) => (
                                      <li
                                        key={download.started_at}
                                        className='space-y-1 border-t pt-2'
                                      >
                                        <div className='flex flex-wrap items-center gap-1.5'>
                                          <span>
                                            {t(
                                              'Local download attempt {{index}}',
                                              {
                                                index: index + 1,
                                              }
                                            )}
                                          </span>
                                          <Badge
                                            variant={
                                              download.outcome === 'failed'
                                                ? 'warning'
                                                : 'outline'
                                            }
                                          >
                                            {t(
                                              imageLabel(
                                                download.outcome ===
                                                  'downloading'
                                                  ? 'processing'
                                                  : download.outcome
                                              )
                                            )}
                                          </Badge>
                                        </div>
                                        <p className='text-muted-foreground'>
                                          {formatTimestampToDate(
                                            download.started_at
                                          )}
                                          {download.finished_at
                                            ? ` – ${formatTimestampToDate(download.finished_at)}`
                                            : null}
                                        </p>
                                        {download.error_message && (
                                          <p className='wrap-anywhere'>
                                            {download.error_message}
                                          </p>
                                        )}
                                      </li>
                                    )
                                  )}
                                </ol>
                              ) : null}
                            </div>
                          ),
                        },
                        {
                          id: 'retry_decision',
                          header: t('Retry decision'),
                          cell: (attempt) =>
                            attempt.retry_decision ? (
                              <div className='min-w-48 space-y-1'>
                                <p>
                                  {t(imageLabel(attempt.retry_decision.action))}
                                </p>
                                <p className='text-muted-foreground'>
                                  {t(imageLabel(attempt.retry_decision.reason))}
                                </p>
                              </div>
                            ) : (
                              '—'
                            ),
                        },
                      ]}
                    />
                  </CollapsibleContent>
                </Collapsible>
              )}
            </DetailSection>
          )}
          <DetailSection
            title={t(generatedResultsTitle)}
            accentClassName='border-l-4 border-l-emerald-500/70'
            action={
              <span className='text-muted-foreground text-xs'>
                {data.storage_providers?.join(', ')}
              </span>
            }
          >
            {props.admin && data.result_delivery_fallback && (
              <p className='text-muted-foreground mb-3 text-sm'>
                {t(data.result_delivery_fallback)}
              </p>
            )}
            {!resultExpired &&
              results.some((result) => result.source === 'upstream') && (
                <p className='text-muted-foreground mb-3 text-sm'>
                  {t(
                    'Upstream links can expire. Save the files you need while they are available.'
                  )}
                </p>
              )}
            {resultExpired && (
              <p className='text-muted-foreground text-sm'>
                {t('File expired')}
              </p>
            )}
            {!resultExpired && data.media_type === 'video' && (
              <VideoResults
                results={results}
                onRefresh={() => {
                  void task.refetch()
                }}
                onRefreshUpstream={
                  canResume
                    ? () => {
                        if (videoReconciliation) {
                          props.onManage('resume', undefined, undefined, true)
                        } else {
                          props.onManage('resume')
                        }
                      }
                    : undefined
                }
              />
            )}
            {!resultExpired && data.media_type === 'audio' && results.length > 0 && (
              <div className='space-y-3'>
                {results.map((result) => (
                  <div key={result.key || result.id} className='space-y-2'>
                    <ArtifactMedia
                      artifact={{
                        key: result.key || String(result.id),
                        type: 'audio',
                        content_url: result.url || result.view_url,
                      }}
                      mediaUrl={result.url || result.view_url}
                      onError={() => void task.refetch()}
                    />
                    <a
                      className='text-primary text-sm underline-offset-4 hover:underline'
                      href={result.url || result.view_url}
                      download
                      rel='noreferrer'
                    >
                      {t('Download')}
                    </a>
                  </div>
                ))}
              </div>
            )}
            {!resultExpired &&
              data.media_type !== 'video' &&
              data.media_type !== 'audio' &&
              images.isLoading && (
                <p role='status' className='text-muted-foreground text-sm'>
                  {t('Loading...')}
                </p>
              )}
            {!resultExpired &&
              data.media_type !== 'video' &&
              data.media_type !== 'audio' &&
              images.isError && (
                <p role='alert' className='text-destructive text-sm'>
                  {images.error.message}
                </p>
              )}
            {!resultExpired &&
              data.media_type !== 'video' &&
              data.media_type !== 'audio' &&
              (images.data?.length ? (
                <ImageResults images={images.data} previewMode='original' />
              ) : (
                !images.isLoading &&
                !images.isError && (
                  <p className='text-muted-foreground text-sm'>
                    {t('No generated images yet')}
                  </p>
                )
              ))}
          </DetailSection>
          <DetailSection
            title={t('Stage timeline')}
            accentClassName='border-l-4 border-l-blue-500/70'
          >
            {task.data.events.length === 0 ? (
              <EmptyState
                className='min-h-24'
                title={t('No history data available')}
              />
            ) : (
              <ol className='space-y-0'>
                {task.data.events.map((event) => (
                  <li
                    key={event.id}
                    className='relative ml-1 border-l pb-5 pl-5 last:border-l-transparent last:pb-0'
                  >
                    <span
                      className={cn(
                        'absolute top-1.5 -left-[5px] size-2 rounded-full',
                        imageTimelineDotClass(event)
                      )}
                      aria-hidden
                    />
                    <div className='flex flex-wrap items-center justify-between gap-2'>
                      <span className='text-sm font-medium'>
                        {t(imageTimelineLabel(event))}
                      </span>
                      <time
                        className='text-muted-foreground text-xs tabular-nums'
                        dateTime={new Date(
                          event.created_at * 1000
                        ).toISOString()}
                      >
                        {formatTimestampToDate(event.created_at)}
                      </time>
                    </div>
                    {props.admin && event.message && (
                      <p className='text-muted-foreground mt-1 text-xs break-words'>
                        {t(event.message)}
                      </p>
                    )}
                  </li>
                ))}
              </ol>
            )}
          </DetailSection>
        </>
      )}
    </Dialog>
  )
}
