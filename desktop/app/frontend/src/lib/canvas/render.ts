// Drawing the layout on a 2D canvas: arrows for edges (fainter from a group to what it holds), a
// shape per node (circle: session, rounded square: step, diamond: watch, hexagon: group) coloured by its state, with a mark of the state
// inside, its title and label below.
import type { Graph, Node, State } from '../graph'
import { anchor, R, type Box, type Layout } from './layout'
import { clip, toScreen, type View } from './view'

// Colors is what the canvas paints with, from the theme (lib/theme.ts).
export interface Colors {
  states: Record<State, string>
  ink: string // titles
  dim: string // labels, edges
  selected: string // the selected nodes' rings, and the selection band
  attention: string // the dot of a node with a notice not seen yet
  bg: string
  font: string // the mono stack
}

// Mark is how a node shows its state besides its colour: a glyph inside, a dashed outline while it
// waits, an arc going round while it works.
export interface Mark {
  glyph: string
  dashed: boolean
  spin: boolean
}

export function mark(s: State): Mark {
  switch (s) {
    case 'pending': return { glyph: '…', dashed: true, spin: false }
    case 'starting': return { glyph: '', dashed: true, spin: true }
    case 'running': return { glyph: '', dashed: false, spin: true }
    case 'watching': return { glyph: '◎', dashed: false, spin: false }
    case 'blocked': return { glyph: '!', dashed: false, spin: false }
    case 'done': return { glyph: '✓', dashed: false, spin: false }
    case 'failed': return { glyph: '✕', dashed: false, spin: false }
    case 'stopped': return { glyph: '■', dashed: false, spin: false }
    default: return { glyph: '?', dashed: false, spin: false }
  }
}

// nodeMark resolves the visual mark for a node, suppressing the circling
// animation when an agent node is waiting for user input.
export function nodeMark(n: Pick<Node, 'state' | 'activity'>): Mark {
  const m = mark(n.state)
  if (n.state === 'running' && n.activity === 'waiting') {
    return { glyph: '', dashed: false, spin: false }
  }
  return m
}

// moving says whether the canvas has to be redrawn over time (a node works).
export const moving = (g: Graph) => [...g.nodes.values()].some((n) => nodeMark(n).spin)

function visibleBounds(v: View, w: number, h: number) {
  const scale = Math.max(v.scale, 0.01)
  const pad = Math.max(R + 12, 16 / scale)
  return {
    left: v.x - pad,
    right: v.x + w / scale + pad,
    top: v.y - pad,
    bottom: v.y + h / scale + pad,
  }
}

// hasVisibleSpinner reports whether any spinning node currently intersects the viewport.
export function hasVisibleSpinner(l: Layout, g: Graph, v: View, w: number, h: number): boolean {
  if (w <= 0 || h <= 0 || v.scale <= 0) return false
  const { left, right, top, bottom } = visibleBounds(v, w, h)
  for (const b of l.boxes.values()) {
    if (b.x + b.w < left || b.x > right || b.y + b.h < top || b.y > bottom) continue
    const n = g.nodes.get(b.id)
    if (n && nodeMark(n).spin) return true
  }
  return false
}

// draw paints everything; attention holds the nodes with an unseen notice, t (ms) turns the arcs.
// Band is the selection rectangle being dragged, in screen space.
export interface Band {
  x0: number
  y0: number
  x1: number
  y1: number
}

interface VisibleNode {
  b: Box
  n: Node
  x: number
  y: number
  col: string
  m: Mark
}

export function draw(ctx: CanvasRenderingContext2D, l: Layout, g: Graph, v: View, w: number, h: number, c: Colors,
  selected: Set<string> = new Set(), attention: Set<string> = new Set(), t = 0, band?: Band) {
  ctx.clearRect(0, 0, w, h)
  if (w <= 0 || h <= 0 || v.scale <= 0) return
  ctx.save()
  const { left: vLeft, right: vRight, top: vTop, bottom: vBottom } = visibleBounds(v, w, h)
  ctx.lineWidth = 1
  // edges: cull by full polyline AABB so lines to/between offscreen nodes stay visible
  ctx.strokeStyle = c.dim
  ctx.fillStyle = c.dim
  const drawArrows = 7 * v.scale >= 2
  for (const e of l.lines) {
    let ex0 = Math.min(e.x1, e.x2), ex1 = Math.max(e.x1, e.x2)
    let ey0 = Math.min(e.y1, e.y2), ey1 = Math.max(e.y1, e.y2)
    for (const bend of e.bends) {
      if (bend.x < ex0) ex0 = bend.x
      if (bend.x > ex1) ex1 = bend.x
      if (bend.y < ey0) ey0 = bend.y
      if (bend.y > ey1) ey1 = bend.y
    }
    if (ex1 < vLeft || ex0 > vRight || ey1 < vTop || ey0 > vBottom) continue
    ctx.globalAlpha = e.part ? 0.55 : 1
    const p = toScreen(v, e.x1, e.y1) // the layout ends the line on both borders
    const q = toScreen(v, e.x2, e.y2)
    ctx.beginPath()
    ctx.moveTo(p.x, p.y)
    let last = p
    for (const bend of e.bends) {
      last = toScreen(v, bend.x, bend.y)
      ctx.lineTo(last.x, last.y)
    }
    ctx.lineTo(q.x, q.y)
    ctx.stroke()
    if (drawArrows) {
      const ang = Math.atan2(q.y - last.y, q.x - last.x)
      const s = Math.min(7 * v.scale, Math.hypot(q.x - last.x, q.y - last.y))
      ctx.beginPath()
      ctx.moveTo(q.x, q.y)
      ctx.lineTo(q.x - s * Math.cos(ang - 0.4), q.y - s * Math.sin(ang - 0.4))
      ctx.lineTo(q.x - s * Math.cos(ang + 0.4), q.y - s * Math.sin(ang + 0.4))
      ctx.closePath()
      ctx.fill()
    }
  }
  ctx.globalAlpha = 1

  // Pass 0: collect visible nodes once
  const visible: VisibleNode[] = []
  for (const b of l.boxes.values()) {
    if (b.x + b.w < vLeft || b.x > vRight || b.y + b.h < vTop || b.y > vBottom) continue
    const n = g.nodes.get(b.id)
    if (!n) continue
    const at = anchor(b)
    const p = toScreen(v, at.x, at.y)
    visible.push({ b, n, x: p.x, y: p.y, col: c.states[n.state] ?? c.dim, m: nodeMark(n) })
  }

  // Pass 1: node shapes, rings, spinners, and attention dots
  const r = R * v.scale
  for (const item of visible) {
    const { b, n, x, y, col, m } = item
    shape(ctx, n.kind, x, y, r)
    ctx.globalAlpha = 0.22
    ctx.fillStyle = col
    ctx.fill()
    ctx.globalAlpha = 1
    ctx.lineWidth = 2 * v.scale
    ctx.strokeStyle = selected.has(b.id) ? c.selected : col
    if (m.dashed) ctx.setLineDash([4 * v.scale, 3 * v.scale])
    ctx.stroke()
    if (m.dashed) ctx.setLineDash([])
    if (selected.has(b.id)) { // a second ring outside: selected stays readable over any state
      shape(ctx, n.kind, x, y, r + 5 * v.scale)
      ctx.strokeStyle = c.selected
      ctx.lineWidth = 1.5 * v.scale
      ctx.stroke()
    }
    if (m.spin) { // a quarter of the outline runs round it
      const ring = r + 2.5 * v.scale
      const len = perimeter(n.kind, ring)
      shape(ctx, n.kind, x, y, ring)
      ctx.setLineDash([len / 4, len])
      ctx.lineDashOffset = -(((t / 700) % (Math.PI * 2)) / (Math.PI * 2)) * len
      ctx.strokeStyle = col
      ctx.lineWidth = 3 * v.scale
      ctx.lineCap = 'round'
      ctx.stroke()
      ctx.lineCap = 'butt'
      ctx.setLineDash([])
      ctx.lineDashOffset = 0
    }
    if (attention.has(b.id)) {
      ctx.beginPath()
      ctx.arc(x + r * 0.72, y - r * 0.72, 5.5 * v.scale, 0, Math.PI * 2)
      ctx.fillStyle = c.attention
      ctx.fill()
      ctx.strokeStyle = c.bg
      ctx.lineWidth = 2 * v.scale
      ctx.stroke()
    }
  }
  ctx.lineWidth = 1

  // Pass 2: glyphs (single ctx.font assignment)
  if (r * 0.9 >= 6 && visible.some((item) => item.m.glyph)) {
    const glyphPx = Math.round(r * 0.9 * 2) / 2
    ctx.textAlign = 'center'
    ctx.textBaseline = 'middle'
    ctx.font = `700 ${glyphPx}px ${c.font}`
    for (const item of visible) {
      if (!item.m.glyph) continue
      ctx.fillStyle = item.col
      ctx.fillText(item.m.glyph, item.x, item.y + r * 0.04)
    }
  }

  // Pass 3: titles (single ctx.font assignment)
  if (12 * v.scale >= 6 && visible.length > 0) {
    const titlePx = Math.round(12 * v.scale * 2) / 2
    const titleFont = `500 ${titlePx}px ${c.font}`
    ctx.textAlign = 'center'
    ctx.textBaseline = 'top'
    ctx.font = titleFont
    ctx.fillStyle = c.ink
    const dy = r + 6 * v.scale
    for (const item of visible) {
      ctx.fillText(fitted(ctx, titleFont, item.n.title, item.b.w * v.scale), item.x, item.y + dy)
    }
  }

  // Pass 4: secondary labels (single ctx.font assignment)
  if (11 * v.scale >= 6 && visible.some((item) => item.n.label)) {
    const labelPx = Math.round(11 * v.scale * 2) / 2
    const labelFont = `${labelPx}px ${c.font}`
    ctx.textAlign = 'center'
    ctx.textBaseline = 'top'
    ctx.font = labelFont
    ctx.fillStyle = c.dim
    const dy = r + 22 * v.scale
    for (const item of visible) {
      if (!item.n.label) continue
      ctx.fillText(fitted(ctx, labelFont, item.n.label, item.b.w * v.scale), item.x, item.y + dy)
    }
  }

  ctx.textAlign = 'start'
  if (band) {
    const x = Math.min(band.x0, band.x1), y = Math.min(band.y0, band.y1)
    ctx.globalAlpha = 0.12
    ctx.fillStyle = c.selected
    ctx.fillRect(x, y, Math.abs(band.x1 - band.x0), Math.abs(band.y1 - band.y0))
    ctx.globalAlpha = 1
    ctx.strokeStyle = c.selected
    ctx.lineWidth = 1
    ctx.strokeRect(x + 0.5, y + 0.5, Math.abs(band.x1 - band.x0), Math.abs(band.y1 - band.y0))
  }
  ctx.restore()
}

// fitted is text clipped to width in the given font, remembered: a spinner redraws the canvas
// 30 times a second, and measuring every title again each time is most of the work.
export const MAX_TEXT_CACHE = 10000
const clipped = new Map<string, string>()
export function fitted(ctx: CanvasRenderingContext2D, font: string, text: string, width: number): string {
  const bucketW = Math.max(1, Math.floor(width / 2) * 2)
  const key = `${font}|${bucketW}|${text}`
  let out = clipped.get(key)
  if (out === undefined) {
    if (clipped.size >= MAX_TEXT_CACHE) {
      let dropped = 0
      const target = Math.floor(MAX_TEXT_CACHE / 4)
      for (const k of clipped.keys()) {
        clipped.delete(k)
        if (++dropped >= target) break
      }
    }
    out = clip(text, bucketW, (s) => ctx.measureText(s).width)
    clipped.set(key, out)
  }
  return out
}

// the outline of a node of this kind around (x, y): a rounded square, a diamond, a hexagon or a circle
function shape(ctx: CanvasRenderingContext2D, kind: string, x: number, y: number, r: number) {
  if (kind === 'step') return roundRect(ctx, x - r, y - r, 2 * r, 2 * r, r / 3)
  ctx.beginPath()
  if (kind === 'group') {
    for (let i = 0; i < 6; i++) {
      const a = (Math.PI / 3) * i
      ctx[i ? 'lineTo' : 'moveTo'](x + r * Math.cos(a), y + r * Math.sin(a))
    }
    ctx.closePath()
  } else if (kind === 'watch') {
    ctx.moveTo(x, y - r)
    ctx.lineTo(x + r, y)
    ctx.lineTo(x, y + r)
    ctx.lineTo(x - r, y)
    ctx.closePath()
  } else ctx.arc(x, y, r, 0, Math.PI * 2)
}

// the length of that outline
function perimeter(kind: string, r: number) {
  if (kind === 'step') return 8 * r - (8 * r) / 3 + (2 * Math.PI * r) / 3 // straight sides less the corners, plus the corner arcs
  if (kind === 'watch') return 4 * Math.SQRT2 * r
  if (kind === 'group') return 6 * r
  return 2 * Math.PI * r
}

function roundRect(ctx: CanvasRenderingContext2D, x: number, y: number, w: number, h: number, r: number) {
  ctx.beginPath()
  ctx.moveTo(x + r, y)
  ctx.arcTo(x + w, y, x + w, y + h, r)
  ctx.arcTo(x + w, y + h, x, y + h, r)
  ctx.arcTo(x, y + h, x, y, r)
  ctx.arcTo(x, y, x + w, y, r)
  ctx.closePath()
}
