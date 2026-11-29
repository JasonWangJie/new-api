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
import type { TFunction } from 'i18next'

import { formatUseTime } from '@/lib/format'

import type { ImageTask, ImageTaskList } from '../types'
import { terminalImageStatus } from './image-request'

const FINAL_ISSUE_STATUSES = new Set([
  'failed',
  'expired',
  'execution_unknown',
  'storage_failed',
  'billing_failed',
])
const RETRY_ACTIONS = new Set([
  'same_account_retry',
  'switch_account',
  'retry_submission',
  'local_reference_fallback',
  'poll_same_job',
  'resume_output',
])
const WAIT_ACTIONS = new Set([
  'wait_local_dependency',
  'wait_account_cooldown',
  'wait_supplier_budget',
  'wait_capacity',
])

export function imageTaskResultExpired(
  task: ImageTask,
  now = Date.now() / 1000
): boolean {
  return (
    task.status === 'succeeded' &&
    (task.result_expired === true ||
      task.storage_status === 'expired' ||
      (Number.isFinite(task.expires_at) &&
        task.expires_at > 0 &&
        task.expires_at <= now))
  )
}

export function imageTaskCanTerminate(
  task: ImageTask,
  now = Date.now() / 1000
): boolean {
  if (!task.can_terminate) return false
  if (task.media_type !== 'video') return !imageTaskResultExpired(task, now)
  if (task.status === 'succeeded') return false
  return (
    task.status !== 'failed' ||
    !['refunded', 'not_billable'].includes(task.billing_status)
  )
}

export function imageTaskCanResume(
  task: ImageTask,
  admin: boolean,
  canManage: boolean,
  now = Date.now() / 1000
): boolean {
  const reconciliation = imageTaskVideoReconciliation(task)
  if (reconciliation) {
    return (
      task.can_resume && admin && canManage && reconciliation.manual_required
    )
  }
  return (
    task.can_resume &&
    !imageTaskResultExpired(task, now) &&
    (canManage || !admin) &&
    (admin || task.error_code !== 'billing_quota_uncertain')
  )
}

export function imageTaskVideoReconciliation(
  task: ImageTask
): ImageTask['video_reconciliation'] | undefined {
  if (
    task.media_type === 'video' &&
    ['queued', 'invoking', 'processing'].includes(task.status)
  ) {
    return task.video_reconciliation
  }
  return undefined
}

export function imageTaskRequiresTerminationConfirmation(
  task: ImageTask
): boolean {
  return (
    task.media_type === 'video' ||
    !!task.termination_requires_quota_reconciliation ||
    (task.termination_requires_reconciliation ??
      task.status === 'execution_unknown')
  )
}

export function imageTaskTerminationLabel(task: ImageTask): string {
  if (task.media_type === 'video') return 'End task and refund'
  return task.status === 'expired' ? 'Mark as failed' : 'Terminate'
}

export function imageTaskProgress(task: ImageTask): number | null {
  if (task.status === 'succeeded' || FINAL_ISSUE_STATUSES.has(task.status)) {
    return null
  }
  return Number.isFinite(task.progress)
    ? Math.min(100, Math.max(0, task.progress))
    : 0
}

export function imageTaskUpstreamProgress(task: ImageTask): number | null {
  const progress = task.upstream_progress
  if (
    typeof progress !== 'number' ||
    !Number.isFinite(progress) ||
    progress < 0 ||
    progress > 100
  ) {
    return null
  }
  return progress
}

export function imageTaskIssue(task: ImageTask): {
  summary: string
  summaryParams?: Record<string, string | number>
  suggestion: string
  stage: string
  pendingAction?: 'retry' | 'wait' | 'review'
  nextAttemptAt: number
  reconciliation?: ImageTask['video_reconciliation']
} | null {
  if (task.status === 'succeeded') return null
  const reconciliation = imageTaskVideoReconciliation(task)
  if (reconciliation) {
    return {
      summary: reconciliation.manual_required
        ? 'Video task requires administrator review'
        : 'Checking the existing video task',
      suggestion: reconciliation.manual_required
        ? 'An administrator must check the existing upstream video task. Reserved quota is retained and no new generation will be submitted.'
        : 'The existing upstream video task is being checked. Reserved quota is retained and no new generation will be submitted.',
      stage: 'poll',
      pendingAction: reconciliation.manual_required ? 'review' : 'wait',
      nextAttemptAt: reconciliation.manual_required
        ? 0
        : reconciliation.next_poll_at,
      reconciliation,
    }
  }
  const decision = task.retry_decision
  const active = ['queued', 'invoking', 'processing'].includes(task.status)
  // A successful poll can retain a previous diagnostic while the accepted job runs.
  if (
    active &&
    decision?.action === 'poll_same_job' &&
    ['upstream_pending', 'recovered', 'capacity_wait'].includes(decision.rule)
  ) {
    return null
  }
  const finalIssue = FINAL_ISSUE_STATUSES.has(task.status)
  const hasError = Boolean(
    task.error_code ||
    task.failure_code ||
    task.error_summary ||
    task.error_message
  )
  if (
    !finalIssue &&
    !(active && (hasError || WAIT_ACTIONS.has(decision?.action || '')))
  ) {
    return null
  }
  let pendingAction: 'retry' | 'wait' | undefined
  const canContinue =
    active || ['storage_failed', 'billing_failed'].includes(task.status)
  if (canContinue && task.error_retryable !== false && decision) {
    if (WAIT_ACTIONS.has(decision.action)) pendingAction = 'wait'
    if (RETRY_ACTIONS.has(decision.action)) pendingAction = 'retry'
  }
  let suggestion = task.error_suggestion_key || task.error_suggestion || ''
  if (!suggestion && pendingAction) {
    if (decision?.action === 'poll_same_job') {
      suggestion =
        'The existing upstream job will be checked again; no new generation will be submitted.'
    } else if (decision?.action === 'resume_output') {
      suggestion =
        'The existing output will be processed again; generation will not be repeated.'
    } else if (decision?.action === 'wait_local_dependency') {
      suggestion =
        'The task is waiting for a local dependency to recover before dispatch.'
    } else if (pendingAction === 'wait') {
      suggestion =
        'The task is waiting for capacity before another upstream submission.'
    } else {
      suggestion =
        'The task is scheduled for another submission within its retry limits.'
    }
  }
  if (
    !suggestion &&
    ['manual_recovery', 'reconcile_unknown'].includes(decision?.action || '')
  ) {
    suggestion =
      'Do not submit again until an administrator has checked the upstream result and billing.'
  }
  return {
    summary:
      task.error_summary_key ||
      task.error_summary ||
      (task.error_message ? 'Failure reason' : task.status),
    summaryParams: task.error_summary_params,
    suggestion,
    stage: task.error_stage || decision?.stage || task.stage || '',
    pendingAction,
    nextAttemptAt: pendingAction
      ? task.next_attempt_at || decision?.next_attempt_at || 0
      : 0,
  }
}

export function formatImageTaskElapsedTime(
  task: ImageTask,
  now = Date.now() / 1000
): string {
  if (!task.created_at) return '—'
  const finishedAt = task.finished_at > 0 ? task.finished_at : undefined
  if (
    finishedAt === undefined &&
    terminalImageStatus(task.status, task.next_attempt_at)
  ) {
    return '—'
  }
  return formatUseTime(Math.max(0, (finishedAt ?? now) - task.created_at))
}

export function imageTaskCost(task: ImageTask): number | null {
  if (task.billing_status === 'refunded') return task.refunded_cost ?? null
  return ['succeeded', 'not_billable', 'settled', 'reserved'].includes(
    task.billing_status
  )
    ? task.cost
    : null
}

export function imageTaskSpecifications(task: ImageTask): string {
  if (task.request_type === 'upscale') {
    const scale = task.scale == null ? task.requested_size : `${task.scale}×`
    return [scale, task.actual_size].filter(Boolean).join(' · ') || '—'
  }
  const requested = task.requested_resolution || task.requested_size
  if (requested && task.actual_size && requested !== task.actual_size) {
    return `${requested} → ${task.actual_size}`
  }
  return task.actual_size || requested || '—'
}

export function imageTaskListSpecifications(
  task: ImageTask,
  t: TFunction
): string {
  if (task.media_type !== 'video') return imageTaskSpecifications(task)
  const duration =
    task.requested_seconds != null
      ? t('{{seconds}}s', { seconds: task.requested_seconds })
      : ''
  return (
    [duration, task.requested_resolution || task.requested_size]
      .filter(Boolean)
      .join(' · ') || '—'
  )
}

export function imageTaskSuccessRate(
  stats?: ImageTaskList['stats']
): number | null {
  const succeeded = stats?.succeeded || 0
  const finished = succeeded + (stats?.failed || 0)
  return finished > 0 ? (succeeded / finished) * 100 : null
}
