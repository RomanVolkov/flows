// Route around padded node outlines using visible corners of obstructing rectangles.
export interface Point { x: number; y: number }
export interface Obstacle { left: number; top: number; right: number; bottom: number }
export type ObstacleQuery = (minX: number, minY: number, maxX: number, maxY: number) => Obstacle[]

export function crosses(a: Point, b: Point, box: Obstacle): boolean {
  // Intersect the open x/y slabs with the segment. Touching a corner or following a side is OK.
  let start = 0, end = 1
  for (const [p, delta, low, high] of [
    [a.x, b.x - a.x, box.left, box.right],
    [a.y, b.y - a.y, box.top, box.bottom],
  ]) {
    if (delta === 0) {
      if (p <= low || p >= high) return false
      continue
    }
    const t1 = (low - p) / delta, t2 = (high - p) / delta
    start = Math.max(start, Math.min(t1, t2))
    end = Math.min(end, Math.max(t1, t2))
    if (start >= end) return false
  }
  return true
}

function shortestPath(from: Point, to: Point, boxes: Obstacle[]): Point[] {
  const points = [from, to]
  for (const b of boxes) {
    for (const x of [b.left, b.right]) for (const y of [b.top, b.bottom]) points.push({x, y})
  }
  const distances = points.map(() => Infinity), previous = points.map(() => -1)
  const visited = new Set<number>()
  distances[0] = 0
  while (true) {
    let next = -1, best = Infinity
    for (let i = 0; i < points.length; i++) {
      if (!visited.has(i) && distances[i] < best) { next = i; best = distances[i] }
    }
    if (next === -1) return []
    if (next === 1) break
    visited.add(next)
    const a = points[next]
    for (let i = 1; i < points.length; i++) {
      const b = points[i], distance = best + Math.hypot(b.x - a.x, b.y - a.y)
      if (distance < distances[i] && !boxes.some(box => crosses(a, b, box))) {
        distances[i] = distance
        previous[i] = next
      }
    }
  }
  const path = []
  for (let i = 1; i !== -1; i = previous[i]) path.push(points[i])
  return path.reverse()
}

export function route(from: Point, to: Point, obstacles: Obstacle[] | ObstacleQuery): Point[] {
  let path = [from, to]
  const known = new Set<Obstacle>()
  const query = typeof obstacles === 'function' ? obstacles : undefined
  while (path.length) {
    let candidates: Obstacle[]
    if (query) {
      let minX = Infinity, minY = Infinity, maxX = -Infinity, maxY = -Infinity
      for (const pt of path) {
        if (pt.x < minX) minX = pt.x
        if (pt.y < minY) minY = pt.y
        if (pt.x > maxX) maxX = pt.x
        if (pt.y > maxY) maxY = pt.y
      }
      candidates = query(minX, minY, maxX, maxY)
    } else {
      candidates = obstacles as Obstacle[]
    }
    const blockers = candidates.filter(box => !known.has(box) &&
      path.some((point, i) => i > 0 && crosses(path[i - 1], point, box)))
    if (!blockers.length) break
    for (const box of blockers) known.add(box)
    path = shortestPath(from, to, [...known])
  }
  return path
}
