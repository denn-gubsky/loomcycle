---
name: Media/animate
description: "Media op=animate — turn an SVG drawing into a Lottie animation by saying which part moves and how: the tracks, the properties, the eases and what a drawing may hold."
---
Builds a Lottie file from a drawing and a list of motions. The runtime writes
the file, so you never write Lottie JSON yourself. It calls no model, costs
nothing and counts against no limit, so you can try again freely.

## Arguments

- `svg` — the drawing: `volume:<name>:<path>`, `volume:inbox:<path>`,
  `document:<scope>/<chunk_id>`, or the SVG itself.
- `duration_ms` — how long the animation is, at most 60000.
- `loop` — `true` if it will be played over and over. A `notes` entry then names
  every track that ends at another value than it starts with, where the picture
  would jump. Whole turns of `rotate` do not. The place that shows the file decides whether it repeats.
- `tracks` — what moves, 1 to 100 of them.
- `alt`, `to` — as for `op=generate`. `to` takes a volume only.

## A track

A track moves one `property` of one `target`, the `id` of an element or a group.
An element with no id is named by its kind and its place among those of that
kind: `path-3` is the third `<path>`, `svg-1` the whole drawing. Definitions such
as gradients do not count. If a target is unknown, the answer lists what there is.

| `property` | Values |
|---|---|
| `opacity` | 0 to 1; it replaces an opacity the element has |
| `x`, `y` | a shift from where it is drawn, in the drawing's units |
| `scale` | 1 is the drawn size, 0 is nothing |
| `rotate` | degrees, clockwise |
| `draw` | 0 to 1, how much of the stroke is there; needs a stroke |
| `fill`, `stroke` | a solid colour such as `"#e4572e"`; on a group it moves only the parts that name no colour of their own |

`scale` and `rotate` are about the centre of the element.

- Give `from` and `to`, with `start` and `end` in milliseconds (the whole
  animation when left out). Before `start` the part shows `from`, after `end`
  it shows `to`.
- Or give 2 to 32 `keyframes`, each `{"at": ms, "value": …}`. A keyframe's own
  `ease` says how it goes on to the next.
- `ease` is `in-out` when left out, or `linear`, `in`, `out`, `overshoot` (past
  the value and back) or `hold` (stay, then jump).

## The drawing

When you write the drawing, give each part you want to move an `id`, and put
parts that move together in one `<g id="…">`. Groups, paths, rectangles, circles, ellipses, lines, polygons,
plain colours and linear and radial gradients can be animated. Text, `use`,
masks, clip paths and patterns are refused by name: draw the shape as a path
instead. What does not draw at all, such as a script or a style sheet, is left
out and named in `left_out`, so set colours on the elements.

A drawing from `op=generate` often has no ids. Read the file and name its parts by
kind and place, rather than change it: the record of a changed copy no longer
says which model drew it or under which licence.

The file goes to the inbox under `generated/`, as `application/json`. Its record,
which `File op=stat` shows, names the drawing and carries the licence in the
drawing's own record.

## Examples

A tick that appears: the circle grows, then the stroke is drawn.

```json
{"op": "animate", "svg": "volume:docs:check.svg", "duration_ms": 900, "alt": "Done", "tracks": [{"target": "circle", "property": "scale", "from": 0, "to": 1, "start": 0, "end": 350, "ease": "overshoot"}, {"target": "tick", "property": "draw", "from": 0, "to": 1, "start": 300, "end": 700, "ease": "out"}]}
```

A dot that pulses, from an SVG in the call:

```json
{"op": "animate", "svg": "<svg viewBox=\"0 0 24 24\"><circle id=\"dot\" cx=\"12\" cy=\"12\" r=\"6\" fill=\"#e4572e\"/></svg>", "duration_ms": 1200, "loop": true, "tracks": [{"target": "dot", "property": "scale", "keyframes": [{"at": 0, "value": 1}, {"at": 600, "value": 1.3}, {"at": 1200, "value": 1}]}]}
```
