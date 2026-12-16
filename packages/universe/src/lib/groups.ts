import { chunkRgb, hexToRgb, hslToRgb, rgbHex, type RGB } from "./colors";
import { fnv1a } from "./hash";
import type { UniverseModel } from "./model";

// Colour by group (RFC HU P6): a host (the Taxonomy studio) names a group per
// document, e.g. the draft cluster it fell in, and the map wears the groups'
// colours instead of the document colour scheme. A document in no group keeps
// its own colour and is dimmed, so the groups stand out.

/** groupRgb is a group's colour when the host gave none: a stable hue from the
 *  key, so a group keeps its colour across reloads and recolourings. */
export function groupRgb(key: string): RGB {
  return hslToRgb((fnv1a(key) % 360) / 360, 0.7, 0.62);
}

/** groupHex is groupRgb as #rrggbb, for a host's legend of its groups. */
export function groupHex(key: string): string {
  return rgbHex(groupRgb(key));
}

// As colors.ts does for an inherited colour: a chunk wears its document's
// group colour, paler than the document star.
const CHUNK_LIGHTEN = 0.35;

export interface GroupColouring {
  /** The colour of chunk c. */
  rgb(c: number): RGB;
  /** Whether chunk c's document is in no group (drawn dimmed). */
  muted(c: number): boolean;
}

/**
 * groupColouring resolves a document → group map against the model: a chunk
 * of a grouped document takes the group's colour (the host's, else the stable
 * one by key; a document star full, its chunks lightened), any other chunk its
 * default colour and is muted.
 */
export function groupColouring(
  m: UniverseModel,
  colourBy: Readonly<Record<string, string>>,
  groupColours?: Readonly<Record<string, string>>,
): GroupColouring {
  const byGroup = new Map<string, RGB>();
  const docRgb: (RGB | null)[] = new Array(m.docCount).fill(null);
  for (let d = 0; d < m.docCount; d++) {
    const g = Object.prototype.hasOwnProperty.call(colourBy, m.doc.id[d]) ? colourBy[m.doc.id[d]] : undefined;
    if (typeof g !== "string" || g === "") continue;
    let rgb = byGroup.get(g);
    if (!rgb) {
      rgb = hexToRgb(groupColours?.[g]) ?? groupRgb(g);
      byGroup.set(g, rgb);
    }
    docRgb[d] = rgb;
  }
  return {
    rgb(c) {
      const di = m.chunk.doc[c];
      const g = docRgb[di];
      if (!g) return chunkRgb(m, c);
      if (m.doc.root[di] === c) return g;
      return g.map((x) => x + (1 - x) * CHUNK_LIGHTEN) as RGB;
    },
    muted: (c) => docRgb[m.chunk.doc[c]] === null,
  };
}
