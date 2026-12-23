import { describe, expect, it } from 'vitest'
import { fromSnapshot, type Edge, type Graph, type Node, type State } from '../graph'
import { layout, type Box, type Layout, type Line } from './layout'
import { draw, fitted, hasVisibleSpinner, mark, MAX_TEXT_CACHE, moving, nodeMark, type Colors } from './render'
import type { View } from './view'

const states: State[] = ['pending', 'starting', 'running', 'watching', 'blocked', 'done', 'failed', 'stopped']

const colors: Colors = {
  states: Object.fromEntries(states.map((s) => [s, '#fff'])) as Record<State, string>,
  ink: '#fff',
  dim: '#888',
  selected: '#0af',
  attention: '#f80',
  bg: '#000',
  font: 'monospace',
}

function mockCtx() {
  let font = ''
  const stats = {
    fontSets: 0,
    texts: [] as string[],
    strokes: 0,
    fills: 0,
    measures: 0,
    lines: [] as { x1: number; y1: number; x2: number; y2: number }[],
  }
  let curX = 0, curY = 0
  const ctx = {
    globalAlpha: 1,
    lineWidth: 1,
    strokeStyle: '',
    fillStyle: '',
    lineCap: 'butt',
    lineDashOffset: 0,
    textAlign: 'start',
    textBaseline: 'alphabetic',
    get font() { return font },
    set font(v: string) { font = v; stats.fontSets++ },
    clearRect() {},
    save() {},
    restore() {},
    beginPath() {},
    closePath() {},
    moveTo(x: number, y: number) { curX = x; curY = y },
    lineTo(x: number, y: number) { stats.lines.push({ x1: curX, y1: curY, x2: x, y2: y }); curX = x; curY = y },
    arc() {},
    arcTo() {},
    stroke() { stats.strokes++ },
    fill() { stats.fills++ },
    fillRect() {},
    strokeRect() {},
    setLineDash() {},
    fillText(text: string) { stats.texts.push(text) },
    measureText(text: string) { stats.measures++; return { width: text.length * 7 } },
  } as unknown as CanvasRenderingContext2D
  return { ctx, stats }
}

const makeNode = (id: string, state: State = 'done', extra: Partial<Node> = {}): Node => ({
  id, kind: 'session', title: `Title-${id}`, label: `lbl-${id}`, state, created: `2026-12-11T00:00:00Z`, updated: '', ...extra,
})

function customLayout(boxes: Box[], lines: Line[] = []): Layout {
  return {
    boxes: new Map(boxes.map((b) => [b.id, b])),
    lines,
    w: 2000,
    h: 2000,
    links: lines.map((e) => ({ from: e.from, to: e.to })),
  }
}

describe('marks', () => {
  it('tells every state apart without its colour', () => {
    const seen = new Set(states.map((s) => JSON.stringify(mark(s))))
    expect(seen.size).toBe(states.length)
  })
  it('turns while a node works', () => {
    expect(mark('running').spin).toBe(true)
    expect(mark('done').spin).toBe(false)
    const g = (s: State) => ({ seq: 0, nodes: new Map([['a', { id: 'a', kind: 'session', state: s }]]), edges: [], sessions: new Map() }) as unknown as Graph
    expect(moving(g('running'))).toBe(true)
    expect(moving(g('blocked'))).toBe(false)
  })
})

describe('viewport culling, LOD, and batching', () => {
  it('culls offscreen nodes while keeping onscreen↔offscreen and viewport-crossing edges', () => {
    const g = fromSnapshot({
      seq: 1,
      nodes: [
        makeNode('on'),
        makeNode('offRight'),
        makeNode('offLeft'),
        makeNode('farA'),
        makeNode('farB'),
      ],
      edges: [],
      sessions: [],
    })
    const l = customLayout(
      [
        { id: 'on', x: 100, y: 100, w: 150, h: 92 },
        { id: 'offRight', x: 2000, y: 100, w: 150, h: 92 },
        { id: 'offLeft', x: -1000, y: 200, w: 150, h: 92 },
        { id: 'farA', x: 2000, y: 2000, w: 150, h: 92 },
        { id: 'farB', x: 2300, y: 2000, w: 150, h: 92 },
      ],
      [
        // Onscreen -> offscreen edge (must be drawn)
        { from: 'on', to: 'offRight', x1: 200, y1: 128, x2: 2050, y2: 128, bends: [] },
        // Offscreen -> offscreen edge crossing viewport (must be drawn)
        { from: 'offLeft', to: 'offRight', x1: -900, y1: 228, x2: 2050, y2: 228, bends: [] },
        // Completely offscreen edge (must be skipped)
        { from: 'farA', to: 'farB', x1: 2100, y1: 2028, x2: 2350, y2: 2028, bends: [] },
      ],
    )
    const { ctx, stats } = mockCtx()
    const v: View = { x: 0, y: 0, scale: 1 }
    draw(ctx, l, g, v, 800, 600, colors)

    // Only the onscreen node's title/label/glyph should be drawn.
    expect(stats.texts).toContain('Title-on')
    expect(stats.texts).toContain('lbl-on')
    expect(stats.texts).not.toContain('Title-offRight')
    expect(stats.texts).not.toContain('Title-farA')

    // Exactly the two viewport-intersecting edges (not the far edge) are stroked.
    // Check that lines with y=128 and y=228 were drawn, and y=2028 was not.
    expect(stats.lines.some((ln) => ln.y1 === 128 && ln.y2 === 128)).toBe(true)
    expect(stats.lines.some((ln) => ln.y1 === 228 && ln.y2 === 228)).toBe(true)
    expect(stats.lines.some((ln) => ln.y1 === 2028 && ln.y2 === 2028)).toBe(false)
  })

  it('skips text and measureText when zoomed out below LOD threshold', () => {
    const g = fromSnapshot({ seq: 1, nodes: [makeNode('a', 'done')], edges: [], sessions: [] })
    const l = customLayout([{ id: 'a', x: 50, y: 50, w: 150, h: 92 }])

    const low = mockCtx()
    draw(low.ctx, l, g, { x: 0, y: 0, scale: 0.25 }, 800, 600, colors)
    expect(low.stats.texts).toHaveLength(0)
    expect(low.stats.measures).toBe(0)
    expect(low.stats.fontSets).toBe(0)

    const normal = mockCtx()
    draw(normal.ctx, l, g, { x: 0, y: 0, scale: 1 }, 800, 600, colors)
    expect(normal.stats.texts).toContain('Title-a')
    expect(normal.stats.texts).toContain('lbl-a')
  })

  it('batches ctx.font assignments to at most 3 per frame across 60 visible nodes', () => {
    const nodes = Array.from({ length: 60 }, (_, i) => makeNode(`n${i}`, 'done'))
    const boxes = nodes.map((n, i) => ({ id: n.id, x: (i % 10) * 160, y: Math.floor(i / 10) * 100, w: 150, h: 92 }))
    const g = fromSnapshot({ seq: 1, nodes, edges: [] as Edge[], sessions: [] })
    const l = customLayout(boxes)
    const { ctx, stats } = mockCtx()
    draw(ctx, l, g, { x: 0, y: 0, scale: 1 }, 2000, 1000, colors)
    expect(stats.fontSets).toBeLessThanOrEqual(3)
    expect(stats.texts.filter((t) => t.startsWith('Title-'))).toHaveLength(60)
  })

  it('evicts only the oldest portion of the fitted text cache when full', () => {
    const { ctx, stats } = mockCtx()
    for (let i = 0; i < MAX_TEXT_CACHE; i++) {
      fitted(ctx, '500 12px monospace', `item-${i}`, 120)
    }
    const recentKey = `item-${MAX_TEXT_CACHE - 1}`
    // Trigger one eviction past MAX_TEXT_CACHE.
    fitted(ctx, '500 12px monospace', 'overflow-entry', 120)
    const before = stats.measures
    // Recent entry must still be cached (no measureText call).
    fitted(ctx, '500 12px monospace', recentKey, 120)
    expect(stats.measures).toBe(before)
  })

  it('detects visible spinners and ignores offscreen or zero-viewport spinners', () => {
    const g = fromSnapshot({ seq: 1, nodes: [makeNode('spin', 'running'), makeNode('idle', 'done')], edges: [], sessions: [] })
    const l = customLayout([
      { id: 'spin', x: 2000, y: 2000, w: 150, h: 92 },
      { id: 'idle', x: 50, y: 50, w: 150, h: 92 },
    ])
    expect(hasVisibleSpinner(l, g, { x: 0, y: 0, scale: 1 }, 800, 600)).toBe(false)
    expect(hasVisibleSpinner(l, g, { x: 1800, y: 1800, scale: 1 }, 800, 600)).toBe(true)
    expect(hasVisibleSpinner(l, g, { x: 1800, y: 1800, scale: 1 }, 0, 600)).toBe(false)
    expect(hasVisibleSpinner(l, g, { x: 1800, y: 1800, scale: 0 }, 800, 600)).toBe(false)
  })

  it('stops spinner animation when an agent node is waiting for input', () => {
    const waitingNode = makeNode('w', 'running', { activity: 'waiting', waitingTurn: 1 })
    const workingNode = makeNode('r', 'running', { activity: 'working' })
    expect(nodeMark(waitingNode)).toEqual({ glyph: '', dashed: false, spin: false })
    expect(nodeMark(workingNode).spin).toBe(true)

    const gWait = fromSnapshot({ seq: 1, nodes: [waitingNode], edges: [], sessions: [] })
    const lWait = customLayout([{ id: 'w', x: 50, y: 50, w: 150, h: 92 }])
    expect(moving(gWait)).toBe(false)
    expect(hasVisibleSpinner(lWait, gWait, { x: 0, y: 0, scale: 1 }, 800, 600)).toBe(false)

    const gWork = fromSnapshot({ seq: 1, nodes: [workingNode], edges: [], sessions: [] })
    const lWork = customLayout([{ id: 'r', x: 50, y: 50, w: 150, h: 92 }])
    expect(moving(gWork)).toBe(true)
    expect(hasVisibleSpinner(lWork, gWork, { x: 0, y: 0, scale: 1 }, 800, 600)).toBe(true)
  })

  it('draws only the visible subset of a 1,100-node graph when zoomed in', () => {
    const nodes = Array.from({ length: 1100 }, (_, i) => makeNode(`n${i}`, 'done'))
    const edges: Edge[] = []
    for (let i = 0; i < 1100; i += 5) {
      for (let j = 0; j < 4; j++) edges.push({ from: `n${i + j}`, to: `n${i + j + 1}` })
    }
    const g = fromSnapshot({ seq: 1, nodes, edges, sessions: [] })
    const l = layout(g)
    const { ctx, stats } = mockCtx()
    draw(ctx, l, g, { x: 0, y: 0, scale: 1 }, 1000, 600, colors)
    const drawnTitles = stats.texts.filter((t) => t.startsWith('Title-'))
    expect(drawnTitles.length).toBeGreaterThan(0)
    expect(drawnTitles.length).toBeLessThan(60)
    expect(stats.fontSets).toBeLessThanOrEqual(3)
  })
})
