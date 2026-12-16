import type { UniverseModel } from "./model";

// Lasso selection (RFC HU P6): the reader draws a closed shape over the map and
// every star whose on-screen point falls inside it is picked. The test is in
// screen space, on the points the scene projects (x, y per star in CSS pixels,
// NaN for a star that is not drawn), so what is picked is what the reader saw
// inside the shape, whatever its depth.

export type LassoPoint = [number, number];

/** inPolygon is the even-odd rule: a point is inside when a ray from it
 *  crosses the polygon's edges an odd number of times. Fewer than three
 *  vertices enclose nothing. */
export function inPolygon(x: number, y: number, poly: readonly LassoPoint[]): boolean {
  if (poly.length < 3) return false;
  let inside = false;
  for (let i = 0, j = poly.length - 1; i < poly.length; j = i++) {
    const [xi, yi] = poly[i];
    const [xj, yj] = poly[j];
    if (yi > y !== yj > y && x < ((xj - xi) * (y - yi)) / (yj - yi) + xi) inside = !inside;
  }
  return inside;
}

/** starsInLasso returns the stars (indexes into xy, two numbers per star)
 *  whose point lies inside the polygon; a NaN point is never inside. */
export function starsInLasso(xy: ArrayLike<number>, poly: readonly LassoPoint[]): number[] {
  const out: number[] = [];
  if (poly.length < 3) return out;
  let minX = Infinity;
  let minY = Infinity;
  let maxX = -Infinity;
  let maxY = -Infinity;
  for (const [px, py] of poly) {
    minX = Math.min(minX, px);
    minY = Math.min(minY, py);
    maxX = Math.max(maxX, px);
    maxY = Math.max(maxY, py);
  }
  const n = Math.floor(xy.length / 2);
  for (let s = 0; s < n; s++) {
    const x = xy[s * 2];
    const y = xy[s * 2 + 1];
    // NaN fails every comparison, so an undrawn star never passes the box.
    if (!(x >= minX && x <= maxX && y >= minY && y <= maxY)) continue;
    if (inPolygon(x, y, poly)) out.push(s);
  }
  return out;
}

/** lassoDocuments names the documents of the given chunk stars, each once, in
 *  the order first met. A star past the chunks (a formation) names none. */
export function lassoDocuments(m: UniverseModel, stars: readonly number[]): string[] {
  const seen = new Set<string>();
  for (const s of stars) {
    if (s < 0 || s >= m.chunkCount) continue;
    seen.add(m.doc.id[m.chunk.doc[s]]);
  }
  return [...seen];
}
