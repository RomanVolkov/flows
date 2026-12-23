import type { LiveSession, WorkflowSummary, Workspace } from './workspace'

export type HarnessStatus = 'working' | 'waiting' | 'unread'

export type Entry = { title: string; detail: string } & (
  | { kind: 'new' | 'settings' | 'find' | 'analytics' | 'help' }
  | { kind: 'workflow'; id: string; digest: string }
  | { kind: 'harness'; id: string; attempt: string; agent: string; status: HarnessStatus }
)

export const actions: Entry[] = [
  { kind: 'new', title: 'New session', detail: '⌘N' },
  { kind: 'settings', title: 'Settings', detail: '⌘.' },
  { kind: 'analytics', title: 'Analytics', detail: 'Tokens by day and model' },
  { kind: 'help', title: 'Help · Keyboard shortcuts', detail: '?' },
  { kind: 'find', title: 'Find an agent…', detail: 'Search live terminals' },
]

export function keyOf(entry: Entry) {
  if (entry.kind === 'harness') return 'harness:' + entry.attempt
  if (entry.kind === 'workflow') return 'workflow:' + entry.id
  return entry.kind
}

export function mainEntries(workflows: WorkflowSummary[]): Entry[] {
  return [...actions, ...workflows.slice().sort((a,b) => a.id.localeCompare(b.id)).map(w => ({
    kind: 'workflow' as const, id: w.id, title: w.id, digest: w.digest, detail: 'Run workflow',
  }))]
}

export function liveHarnesses(workspace: Workspace, sessions: LiveSession[], attention: Set<string> = new Set()): Entry[] {
  const hosts = new Map(sessions.filter(s => s.status === 'running').map(s => [s.attempt_id, s]))
  const nodes = new Map((workspace.nodes ?? []).map(n => [n.id, n]))
  const latest = new Map<string, NonNullable<Workspace['attempts']>[number]>()
  for (const attempt of workspace.attempts ?? []) {
    if (attempt.number > (latest.get(attempt.node_id)?.number ?? -1)) latest.set(attempt.node_id, attempt)
  }
  const entries: Entry[] = []
  for (const [id, attempt] of latest) {
    const node = nodes.get(id), host = hosts.get(attempt.id)
    if (!host || !node || !['harness', 'session'].includes(node.kind)) continue
    if ((node.attempt_id && node.attempt_id !== attempt.id) || !['running','waiting_for_input'].includes(attempt.status)) continue
    let parent = nodes.get(node.parent_id ?? '')
    const seen = new Set([id])
    while (parent && parent.kind !== 'workflow' && !seen.has(parent.id)) {
      seen.add(parent.id)
      parent = nodes.get(parent.parent_id ?? '')
    }
    const agent = host.command.split('/').pop() || 'Agent'
    const isWaiting = attempt.status === 'waiting_for_input' || host.activity === 'waiting'
    const status: HarnessStatus = isWaiting ? (attention.has(id) ? 'unread' : 'waiting') : 'working'
    const statusLabel = host.activity === 'waiting'
      ? 'waiting for input'
      : host.activity === 'working'
        ? 'working'
        : attempt.status.replaceAll('_', ' ')
    entries.push({kind:'harness', id, attempt:attempt.id, agent, status, title:node.name || id,
      detail:[agent, statusLabel, parent?.kind === 'workflow' && parent.name].filter(Boolean).join(' · ')})
  }
  return entries.sort((a,b) => a.title.localeCompare(b.title) || keyOf(a).localeCompare(keyOf(b)))
}

function match(text: string, query: string): number {
  if (text === query) return 10000
  let score = 0, previous = -1
  for (const char of query.replace(/\s/g,'')) {
    const i = text.indexOf(char, previous + 1)
    if (i < 0) return -Infinity
    if (i === 0 || /[\s_./-]/.test(text[i-1])) score += 12
    if (previous >= 0 && i === previous + 1) score += 8
    score -= (i - previous - 1) / (text.length + 1)
    previous = i
  }
  return score + (text.startsWith(query) ? 80 : text.includes(query) ? 40 : 0)
}

export function search(entries: Entry[], input: string): Entry[] {
  const query = input.trim().toLowerCase()
  if (!query) return entries
  return entries.map(entry => {
    const title = match(entry.title.toLowerCase(), query)
    const detail = entry.kind === 'harness' ? match(entry.detail.toLowerCase(), query) : -Infinity
    return {entry, score: Number.isFinite(title) ? title + 1000 : detail}
  }).filter(row => Number.isFinite(row.score)).sort((a,b) => b.score-a.score).map(row => row.entry)
}
