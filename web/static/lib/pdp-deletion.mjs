import { html } from 'https://cdn.jsdelivr.net/gh/lit/dist@3/all/lit-all.min.js'
import { relativePhrase } from '/lib/dateutil.mjs'
import { formatBytes, shortDate, shortHash } from '/lib/pdp-format.mjs'

// The first five are pipeline stages; the last is the pipeline's final action.
const STEPS = [
  { key: 'end_service', name: 'End the service', column: 'End service' },
  { key: 'service_period', name: 'Service period' },
  { key: 'last_payment', name: 'Last payment' },
  { key: 'delete_on_chain', name: 'Delete on chain' },
  { key: 'cleanup_on_chain', name: 'Clean up on chain' },
  { key: 'local_data', name: 'Delete data on this node', column: 'On this node' },
]

const STEP_ICON = { done: '✓', current: '●', failing: '!', stalled: '!', todo: '○' }
const ICON_CLASS = { done: 'ok', current: 'deletion-info', failing: 'deletion-warn', stalled: 'deletion-warn', todo: 'muted' }

const TX_STATUS_TEXT = {
  pending: 'not confirmed yet',
  confirmed: 'confirmed',
  failed: 'failed on chain',
  reorged: 'removed by a chain reorg',
}

const HOUR_MS = 3600000
const DAY_MS = 24 * HOUR_MS

function count(n, unit) {
  const v = Number(n)
  return `${v.toLocaleString('en-US')} ${unit}${v === 1 ? '' : 's'}`
}

// Rounds up, to pair with the elapsed days that round down.
function timeLeft(until) {
  const ms = new Date(until).getTime() - Date.now()
  if (ms <= 0) return ''
  if (ms >= DAY_MS) return `${count(Math.ceil(ms / DAY_MS), 'day')} left`
  if (ms >= HOUR_MS) return `${count(Math.ceil(ms / HOUR_MS), 'hour')} left`
  return `${count(Math.ceil(ms / 60000), 'minute')} left`
}

function duration(seconds) {
  const hours = Number(seconds) / 3600
  if (hours >= 48) return count(Math.round(hours / 24), 'day')
  if (hours >= 1) return count(Math.round(hours), 'hour')
  return count(Math.max(1, Math.round(hours * 60)), 'minute')
}

function dotted(parts) {
  return parts.filter((p) => p).map((p, i) => (i === 0 ? p : html` · ${p}`))
}

function requestLine(del) {
  const by = del.requestedBy === 'operator' ? 'the operator' : del.requestedBy === 'client' ? 'the client' : ''
  if (!by) return ''
  return del.requestedAt ? `Requested by ${by} · ${shortDate(del.requestedAt)}` : `Requested by ${by}`
}

function txHash(tx) {
  return html`<span class="mono" title=${tx.hash}>${shortHash(tx.hash)}</span>`
}

function failureDetail(failure) {
  const task = html`<a href="/pages/task/id/?id=${failure.taskId}">task ${failure.taskId}</a>`
  return html`
    Last attempt failed ${relativePhrase(new Date(failure.at))}. Curio keeps retrying.
    <div class="deletion-error muted">${dotted([failure.error, task])}</div>
  `
}

function sendingDetail(del, tx, sent = 'Sent') {
  if (del.failure) return failureDetail(del.failure)
  if (!tx) return ''
  const line = dotted([
    tx.sentAt ? `${sent} ${relativePhrase(new Date(tx.sentAt))}` : '',
    txHash(tx),
    TX_STATUS_TEXT[tx.status],
  ])
  return del.stalled ? html`${line}. Curio does not resend it.` : line
}

function endServiceDetail(del, status) {
  if (status !== 'done') return sendingDetail(del, del.endService?.tx)
  if (del.endService?.alreadyEnded) return 'Already ended on chain'
  const tx = del.endService?.tx
  if (!tx) return ''
  return dotted([
    tx.sentAt ? `Sent ${shortDate(tx.sentAt)}` : '',
    txHash(tx),
    tx.status === 'reorged' ? TX_STATUS_TEXT.reorged : '',
  ])
}

function servicePeriodDetail(del, status) {
  const sp = del.servicePeriod
  if (!sp?.endAt) return ''
  if (status === 'done') return `Ended ${shortDate(sp.endAt)}`
  const ends = `ends ${shortDate(sp.endAt)}`
  if (!sp.startAt) return dotted([timeLeft(sp.endAt), ends])
  const end = new Date(sp.endAt).getTime()
  const total = Math.max(1, Math.round((end - new Date(sp.startAt)) / DAY_MS))
  const alignedStart = end - total * DAY_MS
  const now = Date.now()
  const elapsed = Math.min(total, Math.max(0, Math.floor((now - alignedStart) / DAY_MS)))
  const left = now < alignedStart ? `${count(total, 'day')} left` : timeLeft(sp.endAt)
  return html`
    ${dotted([`${elapsed} of ${count(total, 'day')}`, left, ends])}
    <div class="deletion-bar" role="progressbar" aria-valuemin="0" aria-valuemax=${total} aria-valuenow=${elapsed}>
      <span style="width: ${(elapsed / total) * 100}%"></span>
    </div>
  `
}

function lastPaymentDetail(del, status) {
  // Without a Curio terminate transaction the row may have skipped the settlement.
  if (status === 'done') return del.endService?.tx ? 'Settled' : ''
  const lp = del.lastPayment
  if (lp?.settled) return "Settled on chain. Waiting for Curio's next check."
  if (lp?.unsettledSeconds > 0) {
    return `Waiting for settlement of the last ${duration(lp.unsettledSeconds)} of service`
  }
  return 'Waiting for the last settlement'
}

function cleanupDetail(del) {
  const c = del.cleanup || {}
  const left = c.slotsLeft != null ? `${Number(c.slotsLeft).toLocaleString('en-US')} left to clean up` : ''
  if (del.failure) return html`${left ? html`${left}<br>` : ''}${failureDetail(del.failure)}`
  if (!c.tx) return left
  return dotted([left, sendingDetail(del, c.tx, left ? 'last batch sent' : 'Last batch sent')])
}

function localDataDetail(del, dataset) {
  if (!dataset) return ''
  const held = `${count(dataset.objectCount ?? 0, 'piece')} · ${formatBytes(dataset.sizeBytes)}`
  return del.step === 'cleanup_on_chain' ? `${held} · kept until cleanup on chain finishes` : held
}

function stepDetail(del, dataset, key, status) {
  if (key === 'local_data') return localDataDetail(del, dataset)
  if (status === 'todo') return ''
  switch (key) {
    case 'end_service':
      return endServiceDetail(del, status)
    case 'service_period':
      return servicePeriodDetail(del, status)
    case 'last_payment':
      return lastPaymentDetail(del, status)
    case 'delete_on_chain':
      return status === 'done' ? '' : sendingDetail(del, del.deleteOnChain?.tx)
    case 'cleanup_on_chain':
      return cleanupDetail(del)
  }
}

function stepStatus(step, { stalled, failing }, index) {
  const current = STEPS.findIndex((s) => s.key === step)
  if (index < current) return 'done'
  if (index > current) return 'todo'
  if (stalled) return 'stalled'
  return failing ? 'failing' : 'current'
}

export function renderDeletionBlock(deletion, dataset) {
  return html`
    <div class="info-block deletion-block mb-3">
      <h2>Deletion <span class="deletion-request muted">${requestLine(deletion)}</span></h2>
      <ol class="list-unstyled mb-0">
        ${STEPS.map((step, i) => {
          const status = stepStatus(deletion.step, { stalled: deletion.stalled, failing: !!deletion.failure }, i)
          return html`
            <li class="deletion-step">
              <span class="deletion-icon ${ICON_CLASS[status]}" aria-hidden="true">${STEP_ICON[status]}</span>
              <span class="deletion-name ${status === 'todo' ? 'muted' : ''}">
                ${step.name}
                ${status === 'current' ? html`<span class="badge-status badge-info ms-2">In progress</span>` : ''}
                ${status === 'failing' ? html`<span class="badge-status badge-warning ms-2">Failing</span>` : ''}
                ${status === 'stalled' ? html`<span class="badge-status badge-warning ms-2">Stalled</span>` : ''}
                ${status === 'done' ? html`<span class="visually-hidden">Done</span>` : ''}
              </span>
              <span class="deletion-detail ${status === 'done' || status === 'todo' ? 'muted' : ''}">${stepDetail(deletion, dataset, step.key, status)}</span>
            </li>
          `
        })}
      </ol>
    </div>
  `
}

function requestedCell(row) {
  const by = row.requestedBy === 'operator' ? 'Operator' : row.requestedBy === 'client' ? 'Client' : ''
  if (!by) return html`<span class="status-muted">—</span>`
  return row.requestedAt ? `${by} · ${relativePhrase(new Date(row.requestedAt))}` : by
}

function stepCell(row, index) {
  const step = STEPS[index]
  if (step.key === 'local_data') {
    return html`<span title=${count(row.objectCount ?? 0, 'piece')}>${formatBytes(row.sizeBytes)}</span>`
  }
  switch (stepStatus(row.step, row, index)) {
    case 'done':
      return html`<span class="status-ok" title="Done">✓</span>`
    case 'todo':
      return html`<span class="status-muted">—</span>`
    case 'failing':
      return html`<span class="badge-status badge-warning">Failing</span>`
    case 'stalled':
      return html`<span class="badge-status badge-warning">Stalled</span>`
    default: {
      const left = step.key === 'service_period' && row.servicePeriodEndsAt ? timeLeft(row.servicePeriodEndsAt) : ''
      return html`<span class="badge-status badge-info">${left || 'In progress'}</span>`
    }
  }
}

export function renderDeletionsTable(items) {
  if (!items?.length) {
    return html`<p class="hint">No deletions in progress.</p>`
  }
  return html`
    <div class="table-responsive">
      <table class="table table-dark table-striped table-sm text-nowrap align-middle">
        <thead>
          <tr>
            <th>Dataset</th>
            <th>Requested</th>
            ${STEPS.map((s) => html`<th>${s.column ?? s.name}</th>`)}
          </tr>
        </thead>
        <tbody>
          ${items.map((row) => html`
            <tr>
              <td><a class="mono" href="/pages/dataset/?id=${row.id}">${row.id}</a></td>
              <td>${requestedCell(row)}</td>
              ${STEPS.map((_, i) => html`<td class=${i === STEPS.length - 1 ? 'mono' : ''}>${stepCell(row, i)}</td>`)}
            </tr>
          `)}
        </tbody>
      </table>
    </div>
  `
}
