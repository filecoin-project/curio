import { html } from 'https://cdn.jsdelivr.net/gh/lit/dist@3/all/lit-all.min.js'
import { relativePhrase } from '/lib/dateutil.mjs'

// The first five steps are stages of the deletion pipeline. The last one is
// its final action, which deletes the dataset record.
const STEPS = [
  { key: 'end_service', name: 'End the service', column: 'End service' },
  { key: 'service_period', name: 'Service period', column: 'Service period' },
  { key: 'last_payment', name: 'Last payment', column: 'Last payment' },
  { key: 'delete_on_chain', name: 'Delete on chain', column: 'Delete on chain' },
  { key: 'cleanup_on_chain', name: 'Clean up on chain', column: 'Clean up on chain' },
  { key: 'local_data', name: 'Delete data on this node', column: 'On this node' },
]

const STEP_ICON = { done: '✓', current: '●', failing: '!', stalled: '!', todo: '○' }

const TX_STATUS_TEXT = {
  pending: 'not confirmed yet',
  confirmed: 'confirmed',
  failed: 'failed on chain',
  reorged: 'removed by a chain reorg',
}

const HOUR_MS = 3600000
const DAY_MS = 24 * HOUR_MS

export const deletionCssText = `
  .deletion-block { margin-bottom: 16px; }
  .deletion-block h2 { display: flex; justify-content: space-between; align-items: baseline; gap: 4px 16px; flex-wrap: wrap; }
  .deletion-request { font-size: 13px; font-weight: 400; color: var(--color-text-secondary); }
  .deletion-steps { list-style: none; margin: 0; padding: 0; }
  .deletion-step {
    display: grid;
    grid-template-columns: 20px minmax(180px, 250px) minmax(0, 1fr);
    gap: 4px 12px;
    padding: 8px 0;
    border-top: 1px solid var(--color-border-muted);
    font-size: 14px;
    line-height: 1.45;
  }
  .deletion-step:first-child { border-top: 0; padding-top: 0; }
  .deletion-step:last-child { padding-bottom: 0; }
  .deletion-icon { text-align: center; font-weight: 600; }
  .deletion-step.done .deletion-icon { color: var(--color-success-fg); }
  .deletion-step.current .deletion-icon { color: var(--color-info-fg); }
  .deletion-step.failing .deletion-icon,
  .deletion-step.stalled .deletion-icon { color: var(--color-warning-fg); }
  .deletion-step.todo .deletion-icon,
  .deletion-step.todo .deletion-name { color: var(--color-text-secondary); }
  .deletion-name { font-weight: 500; }
  .deletion-name .badge-status { margin-left: 8px; }
  .deletion-detail { min-width: 0; color: var(--color-text-secondary); }
  .deletion-step.current .deletion-detail,
  .deletion-step.failing .deletion-detail,
  .deletion-step.stalled .deletion-detail { color: var(--color-text-primary); }
  .deletion-bar {
    height: 6px;
    max-width: 320px;
    margin-top: 6px;
    border-radius: 3px;
    background: var(--color-bg-elevated);
    overflow: hidden;
  }
  .deletion-bar > span { display: block; height: 100%; background: var(--color-info-fg); }
  .deletion-error {
    margin-top: 4px;
    font-family: ui-monospace, monospace;
    font-size: 12px;
    color: var(--color-text-secondary);
    word-break: break-word;
  }
  .deletions-scroll { overflow-x: auto; }
  .deletions-table td, .deletions-table th { white-space: nowrap; vertical-align: middle; }
  .deletions-done { color: var(--color-success-fg); }
  .deletions-later { color: var(--color-text-secondary); }
  @media (max-width: 720px) {
    .deletion-step { grid-template-columns: 20px minmax(0, 1fr); }
    .deletion-detail { grid-column: 2; }
  }
`

function formatBytes(bytes) {
  const n = Number(bytes || 0)
  if (n === 0) return '0 B'
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB']
  let v = n
  let i = 0
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024
    i++
  }
  return `${v.toFixed(v >= 100 ? 0 : v >= 10 ? 1 : 2)} ${units[i]}`
}

function shortDate(value) {
  return new Date(value).toLocaleDateString(undefined, { year: 'numeric', month: 'short', day: 'numeric' })
}

function shortHash(h) {
  if (!h || h.length < 14) return h || '—'
  return `${h.slice(0, 8)}…${h.slice(-6)}`
}

function count(n, unit) {
  const v = Number(n)
  return `${v.toLocaleString('en-US')} ${unit}${v === 1 ? '' : 's'}`
}

// Rounds up: the service period line pairs it with elapsed days, which round
// down. '' once the time has passed.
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

function requestedBy(del) {
  if (del.requestedBy === 'operator') return 'the operator'
  if (del.requestedBy === 'client') return 'the client'
  return ''
}

function requestLine(del) {
  const by = requestedBy(del)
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
    <div class="deletion-error">${dotted([failure.error, task])}</div>
  `
}

// A step that sends a transaction, while it is the current one.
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
      return status === 'done' ? '' : cleanupDetail(del)
    default:
      return ''
  }
}

// stalled and failing describe the step the deletion is at.
function stepStatus(step, { stalled, failing }, index) {
  const current = STEPS.findIndex((s) => s.key === step)
  if (index < current) return 'done'
  if (index > current) return 'todo'
  if (stalled) return 'stalled'
  return failing ? 'failing' : 'current'
}

// deletion: a PDPDataSetDeletion answer in the in_progress state. dataset: the
// PDPDataSetDetail answer for the piece count and size, or null.
export function renderDeletionBlock(deletion, dataset) {
  return html`
    <div class="info-block deletion-block">
      <h2>Deletion <span class="deletion-request">${requestLine(deletion)}</span></h2>
      <ol class="deletion-steps">
        ${STEPS.map((step, i) => {
          const status = stepStatus(deletion.step, { stalled: deletion.stalled, failing: !!deletion.failure }, i)
          return html`
            <li class="deletion-step ${status}">
              <span class="deletion-icon" aria-hidden="true">${STEP_ICON[status]}</span>
              <span class="deletion-name">
                ${step.name}
                ${status === 'current' ? html`<span class="badge-status badge-info">In progress</span>` : ''}
                ${status === 'failing' ? html`<span class="badge-status badge-warning">Failing</span>` : ''}
                ${status === 'stalled' ? html`<span class="badge-status badge-warning">Stalled</span>` : ''}
                ${status === 'done' ? html`<span class="visually-hidden">Done</span>` : ''}
              </span>
              <span class="deletion-detail">${stepDetail(deletion, dataset, step.key, status)}</span>
            </li>
          `
        })}
      </ol>
    </div>
  `
}

function requestedCell(row) {
  const by = row.requestedBy === 'operator' ? 'Operator' : row.requestedBy === 'client' ? 'Client' : ''
  if (!by) return html`<span class="deletions-later">—</span>`
  return row.requestedAt ? `${by} · ${relativePhrase(new Date(row.requestedAt))}` : by
}

function stepCell(row, index) {
  const step = STEPS[index]
  if (step.key === 'local_data') {
    return html`<span title=${count(row.objectCount ?? 0, 'piece')}>${formatBytes(row.sizeBytes)}</span>`
  }
  switch (stepStatus(row.step, row, index)) {
    case 'done':
      return html`<span class="deletions-done" title="Done">✓</span>`
    case 'todo':
      return html`<span class="deletions-later">—</span>`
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
    <div class="deletions-scroll">
      <table class="table table-dark table-striped table-sm deletions-table">
        <thead>
          <tr>
            <th>Dataset</th>
            <th>Requested</th>
            ${STEPS.map((s) => html`<th>${s.column}</th>`)}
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
