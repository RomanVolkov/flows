// Layout of the node graph. Every node is a node, a group too: a group is linked to what it holds
// (each child no sibling leads to), and each connected graph is laid out in layers from left to right
// along the edges; separate graphs and single nodes are stacked vertically. Pure functions: the canvas
// draws what they return.
import { crosses, route, type Obstacle, type Point } from './route'
import type { Edge, Graph, Node } from '../graph'

export const R = 22 // radius of a node
export const LEAF_W = 150 // room for a node with its label under it
export const LEAF_H = 92
const GAP_X = 60
const GAP_Y = 24
const ROW_GAP = 48
export const MAX_ROW = 1800 // packing width

export interface Box {
  id: string
  x: number // top left, absolute
  y: number
  w: number
  h: number
}

export interface Line {
  from: string
  to: string
  reason?: string
  part?: boolean // a group to what it holds
  bends: Point[]
  x1: number
  y1: number
  x2: number
  y2: number
}

export interface Layout {
  boxes: Map<string, Box>
  lines: Line[]
  w: number
  h: number
  // the edges layout followed: the graph's, and a group's to what it holds
  links: (Edge & { part?: boolean })[]
  // where shift moved each node by its own (or, never moved itself, by the node that made it)
  own?: Map<string, { x: number; y: number }>
}

interface Sized {
  id: string
  w: number
  h: number
  place: (x: number, y: number, out: Map<string, Box>) => void
}

// center of a node's shape: it sits at the top middle of its box, its label below
export function anchor(b: Box): { x: number; y: number } {
  return { x: b.x + b.w / 2, y: b.y + R + 6 }
}

// the outline a line ends at: a node's shape, with the room of its ring
const RIM = R + 6
function rim(b: Box, kind: string | undefined, toward: { x: number; y: number }): { x: number; y: number } {
  const c = anchor(b)
  const dx = toward.x - c.x, dy = toward.y - c.y
  const len = Math.hypot(dx, dy) || 1
  const ux = dx / len, uy = dy / len
  let t: number
  const x = Math.abs(ux), y = Math.abs(uy)
  if (kind === 'step') {
    const major = Math.max(x, y), minor = Math.min(x, y)
    const corner = RIM / 3, flat = RIM - corner
    t = RIM / major
    if (minor * t > flat) {
      const projection = flat * (x + y)
      t = projection + Math.sqrt(projection ** 2 - 2 * flat ** 2 + corner ** 2)
    }
  } else if (kind === 'watch') t = RIM / (x + y)
  else if (kind === 'group') t = RIM / Math.max(2 * y / Math.sqrt(3), x + y / Math.sqrt(3))
  else t = RIM
  return { x: c.x + ux * t, y: c.y + uy * t }
}

const ROUTE_CELL = 256

function routedLines(links: Layout['links'], boxes: Map<string, Box>, g: Graph): Line[] {
  type IndexedObstacle = Obstacle & { id: string; idx: number }
  const grid = new Map<number, Map<number, IndexedObstacle[]>>()
  let count = 0
  for (const b of boxes.values()) {
    const c = anchor(b), pad = RIM + 3
    const obs: IndexedObstacle = { id: b.id, idx: count++, left: c.x - pad, right: c.x + pad, top: c.y - pad, bottom: c.y + pad }
    const x0 = Math.floor(obs.left / ROUTE_CELL), x1 = Math.floor(obs.right / ROUTE_CELL)
    const y0 = Math.floor(obs.top / ROUTE_CELL), y1 = Math.floor(obs.bottom / ROUTE_CELL)
    for (let cx = x0; cx <= x1; cx++) {
      let col = grid.get(cx)
      if (!col) grid.set(cx, (col = new Map()))
      for (let cy = y0; cy <= y1; cy++) {
        let bucket = col.get(cy)
        if (!bucket) col.set(cy, (bucket = []))
        bucket.push(obs)
      }
    }
  }
  const stamps = new Int32Array(count)
  let stamp = 0
  const query = (minX: number, minY: number, maxX: number, maxY: number, skipA: string, skipB: string): Obstacle[] => {
    const s = ++stamp
    const out: Obstacle[] = []
    const x0 = Math.floor(minX / ROUTE_CELL), x1 = Math.floor(maxX / ROUTE_CELL)
    const y0 = Math.floor(minY / ROUTE_CELL), y1 = Math.floor(maxY / ROUTE_CELL)
    for (let cx = x0; cx <= x1; cx++) {
      const col = grid.get(cx)
      if (!col) continue
      for (let cy = y0; cy <= y1; cy++) {
        const bucket = col.get(cy)
        if (!bucket) continue
        for (let i = 0; i < bucket.length; i++) {
          const obs = bucket[i]
          if (stamps[obs.idx] === s) continue
          stamps[obs.idx] = s
          if (obs.id === skipA || obs.id === skipB) continue
          if (obs.right >= minX && obs.left <= maxX && obs.bottom >= minY && obs.top <= maxY) {
            out.push(obs)
          }
        }
      }
    }
    return out
  }

  const lines: Line[] = []
  for (const edge of links) {
    const a = boxes.get(edge.from), b = boxes.get(edge.to)
    if (!a || !b || a === b) continue
    const start = anchor(a), end = anchor(b)
    if (start.x === end.x && start.y === end.y) continue
    const minX = Math.min(start.x, end.x), maxX = Math.max(start.x, end.x)
    const minY = Math.min(start.y, end.y), maxY = Math.max(start.y, end.y)
    const initial = query(minX, minY, maxX, maxY, a.id, b.id)
    let obstructed = false
    for (let i = 0; i < initial.length; i++) {
      if (crosses(start, end, initial[i])) {
        obstructed = true
        break
      }
    }
    const path = obstructed
      ? route(start, end, (x0, y0, x1, y1) => query(x0, y0, x1, y1, a.id, b.id))
      : [start, end]
    if (path.length < 2) continue
    const p = rim(a, g.nodes.get(a.id)?.kind, path[1])
    const q = rim(b, g.nodes.get(b.id)?.kind, path[path.length - 2])
    // Hide a connector when overlapping endpoints leave no visible shaft.
    if (path.length === 2 && (q.x-p.x)*(end.x-start.x)+(q.y-p.y)*(end.y-start.y) <= 0) continue
    lines.push({...edge, x1:p.x, y1:p.y, x2:q.x, y2:q.y, bends:path.slice(1,-1)})
  }
  return lines
}

const parentOf = (g: Graph, id: string) => {
  const p = g.nodes.get(id)?.parent
  return p && g.nodes.has(p) ? p : ''
}

// parts are the links from a group to what it holds: to each child that neither the group nor a
// sibling leads to (the first step of a chain; the steps after it hang off that one)
function parts(g: Graph): (Edge & { part: true })[] {
  const led = new Set<string>()
  for (const e of g.edges) {
    const p = parentOf(g, e.to)
    if (p && (e.from === p || parentOf(g, e.from) === p)) led.add(e.to)
  }
  const out: (Edge & { part: true })[] = []
  for (const n of g.nodes.values()) {
    const p = parentOf(g, n.id)
    if (p && !led.has(n.id)) out.push({ from: p, to: n.id, part: true })
  }
  return out
}

// topologyKey summarizes only the fields of Graph that affect layout() and shift()
// (node IDs, parents, kinds, creation timestamps, and valid edges in order).
export function topologyKey(g: Graph): string {
  const order = (a: Node, b: Node) => a.created.localeCompare(b.created) || a.id.localeCompare(b.id)
  const nodes = [...g.nodes.values()].sort(order)
  const parts: string[] = []
  for (const n of nodes) {
    parts.push(`${n.id}\x1f${parentOf(g, n.id)}\x1f${n.kind}\x1f${n.created}`)
  }
  parts.push('\x1d')
  for (const e of g.edges) {
    if (!g.nodes.has(e.from) || !g.nodes.has(e.to)) continue
    parts.push(`${e.from}\x1f${e.to}\x1f${e.reason ?? ''}`)
  }
  return parts.join('\x1e')
}

export function createLayoutCache() {
  let baseKey = ''
  let baseGraph: Graph | undefined
  let baseLayout: Layout | undefined
  let shiftedBase: Layout | undefined
  let shiftedOffsets: Offsets | undefined
  let shiftedLayout: Layout | undefined
  return {
    base(g: Graph, key = topologyKey(g)): Layout {
      if (baseLayout && key === baseKey) return baseLayout
      baseKey = key
      baseGraph = g
      baseLayout = layout(g)
      return baseLayout
    },
    shifted(b: Layout, offsets: Offsets, g?: Graph): Layout {
      if (shiftedLayout && shiftedBase === b && shiftedOffsets === offsets) return shiftedLayout
      shiftedBase = b
      shiftedOffsets = offsets
      shiftedLayout = shift(b, baseGraph ?? g!, offsets)
      return shiftedLayout
    },
  }
}

export function layout(g: Graph): Layout {
  const order = (a: Node, b: Node) => a.created.localeCompare(b.created) || a.id.localeCompare(b.id)
  const nodes = [...g.nodes.values()].sort(order)
  const edges = [...g.edges.filter((e) => g.nodes.has(e.from) && g.nodes.has(e.to)), ...parts(g)]
  const items: Sized[] = nodes.map((n) => ({
    id: n.id, w: LEAF_W, h: LEAF_H,
    place: (x, y, out) => out.set(n.id, { id: n.id, x, y, w: LEAF_W, h: LEAF_H }),
  }))
  const top = arrange(items, edges)
  const boxes = new Map<string, Box>()
  top.place(0, 0, boxes)
  const lines = routedLines(edges, boxes, g)
  return { boxes, lines, w: top.w, h: top.h, links: edges }
}

// arrange lays out the nodes: connected ones in horizontal layers, then separate graphs stacked vertically.
function arrange(items: Sized[], edges: Edge[]): { w: number; h: number; place: Sized['place'] } {
  const ids = new Set(items.map((i) => i.id))
  const local = edges.filter((e) => ids.has(e.from) && ids.has(e.to) && e.from !== e.to)
  const comps = components(items, local)
  const parts = comps.map((c) => layered(c, local))
  const pos: { x: number; y: number }[] = []
  let y = 0, w = 0
  for (const p of parts) {
    pos.push({ x: 0, y })
    y += p.h + ROW_GAP
    w = Math.max(w, p.w)
  }
  const h = parts.length ? y - ROW_GAP : 0
  return { w, h, place: (ox, oy, out) => parts.forEach((p, i) => p.place(ox + pos[i].x, oy + pos[i].y, out)) }
}

function components(items: Sized[], edges: Edge[]): Sized[][] {
  const parent = new Map(items.map((i) => [i.id, i.id]))
  const find = (a: string): string => {
    while (parent.get(a) !== a) a = parent.get(a)!
    return a
  }
  for (const e of edges) parent.set(find(e.from), find(e.to))
  const groups = new Map<string, Sized[]>()
  for (const i of items) {
    const r = find(i.id)
    if (!groups.has(r)) groups.set(r, [])
    groups.get(r)!.push(i)
  }
  return [...groups.values()]
}

// layered places one connected component: layer = longest path from a source (a cycle, which the
// store refuses, is broken by visit order); within a layer, nodes follow the mean row of their
// predecessors.
function layered(items: Sized[], edges: Edge[]): { w: number; h: number; place: Sized['place'] } {
  const byId = new Map(items.map((i) => [i.id, i]))
  const preds = new Map<string, string[]>(items.map((i) => [i.id, []]))
  for (const e of edges) if (byId.has(e.from) && byId.has(e.to)) preds.get(e.to)!.push(e.from)
  const layer = new Map<string, number>()
  const visiting = new Set<string>()
  const depth = (id: string): number => {
    if (layer.has(id)) return layer.get(id)!
    if (visiting.has(id)) return 0
    visiting.add(id)
    const d = Math.max(-1, ...preds.get(id)!.map(depth)) + 1
    visiting.delete(id)
    layer.set(id, d)
    return d
  }
  items.forEach((i) => depth(i.id))
  const layers: Sized[][] = []
  for (const i of items) (layers[layer.get(i.id)!] ??= []).push(i)
  const row = new Map<string, number>()
  for (const l of layers) {
    if (!l) continue
    const key = (i: Sized) => {
      const ps = preds.get(i.id)!.filter((p) => row.has(p))
      return ps.length ? ps.reduce((s, p) => s + row.get(p)!, 0) / ps.length : Infinity
    }
    l.sort((a, b) => key(a) - key(b))
    l.forEach((i, k) => row.set(i.id, k))
  }
  const colW = layers.map((l) => Math.max(0, ...(l ?? []).map((i) => i.w)))
  const colH = layers.map((l) => (l ?? []).reduce((s, i) => s + i.h, 0) + Math.max(0, (l?.length ?? 0) - 1) * GAP_Y)
  const w = colW.reduce((s, c) => s + c, 0) + Math.max(0, layers.length - 1) * GAP_X
  const h = Math.max(0, ...colH)
  return {
    w, h,
    place: (ox, oy, out) => {
      let x = ox
      layers.forEach((l, k) => {
        let y = oy + (h - colH[k]) / 2 // each column centred
        for (const i of l ?? []) {
          i.place(x + (colW[k] - i.w) / 2, y, out)
          y += i.h + GAP_Y
        }
        x += colW[k] + GAP_X
      })
    },
  }
}

// hit returns the node at a point in layout space.
export function hit(l: Layout, x: number, y: number): string | undefined {
  for (const b of l.boxes.values()) if (x >= b.x && y >= b.y && x <= b.x + b.w && y <= b.y + b.h) return b.id
  return undefined
}

// within returns the nodes whose mark is inside a rectangle in layout space (corners in any order).
export function within(l: Layout, x0: number, y0: number, x1: number, y1: number): string[] {
  const [left, right] = x0 < x1 ? [x0, x1] : [x1, x0]
  const [top, bottom] = y0 < y1 ? [y0, y1] : [y1, y0]
  const out: string[] = []
  for (const b of l.boxes.values()) {
    const a = anchor(b)
    if (a.x >= left && a.x <= right && a.y >= top && a.y <= bottom) out.push(b.id)
  }
  return out
}

// Offsets are where a person moved nodes, in layout units from where the layout put them.
export type Offsets = Record<string, { x: number; y: number }>

// shift moves the boxes by the offsets: a node by its own and its groups', so a group takes what
// it holds along; a node never moved itself goes with the node that made it (the first link into
// it), so it stays near it. What the layout placed is then pushed down clear of what was moved.
// The lines follow.
export function shift(l: Layout, g: Graph, offsets: Offsets): Layout {
  if (Object.keys(offsets).length === 0) return l
  const maker = new Map<string, string>() // a group's link to what it holds is not making it
  for (const e of l.links) if (!e.part && !maker.has(e.to)) maker.set(e.to, e.from)
  const own = new Map<string, { x: number; y: number }>()
  const seen = new Set<string>()
  // own is how far a node moved by itself: its offset, or as far as its maker moved beyond the
  // groups they share
  const ownOf = (id: string): { x: number; y: number } => {
    if (own.has(id)) return own.get(id)!
    let o = offsets[id]
    const m = maker.get(id)
    if (!o && m && !seen.has(id)) {
      seen.add(id)
      const a = total(m), b = total(parentOf(g, id))
      o = { x: a.x - b.x, y: a.y - b.y }
    }
    o ??= { x: 0, y: 0 }
    own.set(id, o)
    return o
  }
  const total = (id: string): { x: number; y: number } => {
    let x = 0, y = 0
    for (let n = id; n; n = parentOf(g, n)) {
      const o = ownOf(n)
      ;(x += o.x), (y += o.y)
    }
    return { x, y }
  }
  const boxes = new Map<string, Box>()
  for (const b of l.boxes.values()) {
    const o = total(b.id)
    boxes.set(b.id, { ...b, x: b.x + o.x, y: b.y + o.y })
  }
  const kids = new Map<string, string[]>()
  for (const id of boxes.keys()) {
    const p = parentOf(g, id)
    if (!kids.has(p)) kids.set(p, [])
    kids.get(p)!.push(id)
  }
  const moveTree = (id: string, dy: number) => {
    boxes.get(id)!.y += dy
    for (const c of kids.get(id) ?? []) moveTree(c, dy)
  }
  const depth = (id: string) => {
    let d = 0
    for (let n = parentOf(g, id); n; n = parentOf(g, n)) d++
    return d
  }
  const hits = (a: Box, b: Box) =>
    a.x < b.x + b.w + GAP_Y && b.x < a.x + a.w + GAP_Y &&
    a.y < b.y + b.h + GAP_Y && b.y < a.y + a.h + GAP_Y
  const created = (id: string) => g.nodes.get(id)?.created ?? ''
  const cmpId = (a: string, b: string) => created(a).localeCompare(created(b)) || a.localeCompare(b)

  // Group boxes into connected components along l.links so collisions can be resolved
  // both inside a component (siblings) and across components (whole subgraphs stay intact).
  const compParent = new Map<string, string>([...boxes.keys()].map((id) => [id, id]))
  const findComp = (id: string): string => {
    while (compParent.get(id) !== id) id = compParent.get(id)!
    return id
  }
  for (const e of l.links) {
    if (compParent.has(e.from) && compParent.has(e.to)) {
      compParent.set(findComp(e.from), findComp(e.to))
    }
  }
  const compMap = new Map<string, string[]>()
  for (const id of boxes.keys()) {
    const r = findComp(id)
    if (!compMap.has(r)) compMap.set(r, [])
    compMap.get(r)!.push(id)
  }

  // 1. Intra-component collisions: deepest siblings first, unmoved nodes clear moved siblings.
  const containers = [...kids.keys()].sort((a, b) => (b ? depth(b) + 1 : 0) - (a ? depth(a) + 1 : 0))
  for (const cid of containers) {
    const ids = kids.get(cid)!
    const byComp = new Map<string, string[]>()
    for (const id of ids) {
      const r = findComp(id)
      if (!byComp.has(r)) byComp.set(r, [])
      byComp.get(r)!.push(id)
    }
    for (const group of byComp.values()) {
      const placed = group.filter((id) => offsets[id]).map((id) => boxes.get(id)!)
      for (const id of group.filter((id) => !offsets[id]).sort(cmpId)) {
        const b = boxes.get(id)!
        for (let i = 0; i < 1000; i++) {
          const hit = placed.find((o) => hits(b, o))
          if (!hit) break
          moveTree(id, hit.y + hit.h + GAP_Y - b.y)
        }
        placed.push(b)
      }
    }
  }

  // 2. Cross-component collisions: keep every component intact and push overlapping components
  // down so an automatically expanding graph never overlaps existing nodes or subgraphs.
  const compList = [...compMap.values()].map((ids) => {
    const sortedIds = [...ids].sort(cmpId)
    const compBoxes = ids.map((id) => boxes.get(id)!)
    const pinned = ids.some((id) => Boolean(offsets[id]))
    let left = Infinity, right = -Infinity, top = Infinity, bottom = -Infinity
    for (const b of compBoxes) {
      if (b.x < left) left = b.x
      if (b.x + b.w > right) right = b.x + b.w
      if (b.y < top) top = b.y
      if (b.y + b.h > bottom) bottom = b.y + b.h
    }
    return { ids, boxes: compBoxes, firstId: sortedIds[0], pinned, left, right, top, bottom }
  })
  compList.sort((a, b) => {
    if (a.pinned !== b.pinned) return a.pinned ? -1 : 1
    if (a.pinned) return a.top - b.top || a.left - b.left || cmpId(a.firstId, b.firstId)
    return cmpId(a.firstId, b.firstId)
  })
  const placedComps: { boxes: Box[]; left: number; right: number; top: number; bottom: number }[] = []
  let maxPlacedBottom = -Infinity
  for (const comp of compList) {
    if (comp.top < maxPlacedBottom + GAP_Y) {
      for (let i = 0; i < 1000; i++) {
        let dy = 0
        for (let p = 0; p < placedComps.length; p++) {
          const pc = placedComps[p]
          if (comp.left >= pc.right + GAP_Y || pc.left >= comp.right + GAP_Y ||
              comp.top >= pc.bottom + GAP_Y || pc.top >= comp.bottom + GAP_Y) {
            continue
          }
          for (const b of comp.boxes) {
            for (const o of pc.boxes) {
              if (hits(b, o)) dy = Math.max(dy, o.y + o.h + GAP_Y - b.y)
            }
          }
        }
        if (dy <= 0) break
        for (const b of comp.boxes) b.y += dy
        comp.top += dy
        comp.bottom += dy
        if (comp.top >= maxPlacedBottom + GAP_Y) break
      }
    }
    placedComps.push({ boxes: comp.boxes, left: comp.left, right: comp.right, top: comp.top, bottom: comp.bottom })
    if (comp.bottom > maxPlacedBottom) maxPlacedBottom = comp.bottom
  }
  const lines = routedLines(l.links, boxes, g)
  let w = 0, h = 0
  for (const b of boxes.values()) (w = Math.max(w, b.x + b.w)), (h = Math.max(h, b.y + b.h))
  return { boxes, lines, w, h, links: l.links, own }
}
