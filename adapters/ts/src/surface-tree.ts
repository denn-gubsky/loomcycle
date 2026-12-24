/**
 * The UI tree of a FluidUI surface: what `Surface op=open`, `render` and
 * `patch` take, node by node (docs/fluidui/tree-and-catalog.md). Types only.
 *
 * {@link SurfaceNode} is a union on `type`. It names every prop the runtime
 * checks or the page reads, so a misspelt one is a compile error, although
 * the runtime keeps a prop it does not know. Bounds (lengths, counts, ranges)
 * are the runtime's to check; the comments give those worth knowing. An
 * optional prop is left out, not `null`: only a patch's `update` takes `null`,
 * to remove one.
 *
 * tests/surface-tree-drift.test.ts holds these to the runtime's own catalog.
 */

/** An RFC 6901 pointer into the surface's data model, such as `/score/home`. */
export type SurfacePointer = string;

/** Who sees a node of a shared surface. */
export type SurfaceAudience = "owner" | "participants" | "viewers" | `user:${string}` | `group:${string}`;

/** A word the page styles; any other is drawn plain. */
type OpenWord<T extends string> = T | (string & {});

/** The tones of a gauge's band, a chart's series and a map's marker. */
export type SurfaceTone = "good" | "warn" | "bad" | "muted" | "accent";
export type SurfaceVariant = "primary" | "secondary" | "ghost" | "danger";
export type SurfaceSize = "sm" | "md" | "lg";
export type SurfaceAspect = "1:1" | "4:3" | "3:2" | "16:9" | "21:9" | "3:4" | "9:16";
export type SurfaceFit = "contain" | "cover";
export type SurfaceWidth = "xs" | "sm" | "md" | "lg" | "xl" | "full";
export type SurfaceScope = "agent" | "user" | "tenant";

// ── Motion, effects and events ─────────────────────────────────────────────

export type SurfaceAttention = "pulse" | "shake" | "glow";

export interface SurfaceMotion {
  enter?: "fade" | "rise" | "drop" | "scale" | "none";
  /** Played each time the value of `cue` changes; needs a `cue`. */
  attention?: SurfaceAttention;
  /** A value you change, or a pointer (a string starting with `/`). */
  cue?: string | number | boolean | SurfacePointer;
  loop?: "spin" | "bob" | "breathe" | "none";
}

/** Draws the eye to the node `motion` names. */
export interface SurfaceMotionEffect {
  motion: string;
  attention: SurfaceAttention;
  /** 0 to 5000. */
  delay_ms?: number;
  sound?: never;
  lottie?: never;
}

/** Plays the `sound` node of this id. */
export interface SurfaceSoundEffect {
  sound: string;
  /** 0 to 1; the node's own when left out. */
  volume?: number;
  delay_ms?: number;
  motion?: never;
  lottie?: never;
}

/** Plays the `lottie` node of this id, or a part of it. */
export interface SurfaceLottieEffect {
  lottie: string;
  /** A marker's name, or `[from, to]` in frames. */
  segment?: string | [from: number, to: number];
  loop?: boolean;
  speed?: number;
  stop?: false;
  delay_ms?: number;
  motion?: never;
  sound?: never;
}

/** Stops the `lottie` node of this id where it is. */
export interface SurfaceLottieStopEffect {
  lottie: string;
  stop: true;
  segment?: never;
  loop?: false;
  speed?: never;
  delay_ms?: number;
  motion?: never;
  sound?: never;
}

export type SurfaceEffect =
  | SurfaceMotionEffect
  | SurfaceSoundEffect
  | SurfaceLottieEffect
  | SurfaceLottieStopEffect;

interface SurfaceTriggerBase {
  path: SurfacePointer;
  /** 1 to 8. */
  effects: SurfaceEffect[];
}

/** Effects the page plays when a value of the data changes. */
export type SurfaceTrigger =
  | (SurfaceTriggerBase & { on: "change" | "rise" | "fall"; value?: never })
  | (SurfaceTriggerBase & { on: "equals"; value: string | number | boolean });

/** One entry of a node's `on`. */
export interface SurfaceHandler {
  /** The event sent: a-z, 0-9 and `_`, starting with a letter, at most 32. */
  event: string;
  /** Brings the agent back (channel `events`); else the event waits on `input`. */
  wake?: boolean;
  /** A patch the runtime applies when the event fires. */
  then?: SurfacePatchOp[];
  /** Refused when the node changed since the person saw it. */
  exclusive?: boolean;
  /** Claims the node for the first person. */
  claim?: boolean;
  effects?: SurfaceEffect[];
  /** Plays `effects` on the surface's other people's pages too. */
  share?: boolean;
}

type Gestures<G extends string> = { [K in G]?: SurfaceHandler };
type Bound<P extends string> = { [K in P]?: SurfacePointer };

// ── Media ──────────────────────────────────────────────────────────────────

/** A file of the workspace, read live. */
export interface SurfaceFileSource {
  file: string;
  document?: never;
  volume?: never;
  inbox?: never;
  media?: never;
}

interface PinnedSource {
  /** The SHA-256 the runtime pinned the file under; it writes this itself. */
  media?: string;
  /** A pinned clip's length; the runtime writes this itself. */
  duration_ms?: number;
  file?: never;
}

export interface SurfaceDocumentSource extends PinnedSource {
  document: SurfaceChunkRef;
  volume?: never;
  inbox?: never;
}

export interface SurfaceVolumeSource extends PinnedSource {
  volume: { name: string; path: string };
  document?: never;
  inbox?: never;
}

/** A file of the run's inbox, by its path there. */
export interface SurfaceInboxSource extends PinnedSource {
  inbox: string;
  document?: never;
  volume?: never;
}

/** A file the tenant already holds, by its SHA-256. */
export interface SurfaceMediaSource extends PinnedSource {
  media: string;
  document?: never;
  volume?: never;
  inbox?: never;
}

/** Where a picture, clip, sound or animation comes from: exactly one place. */
export type SurfaceSource =
  | SurfaceFileSource
  | SurfaceDocumentSource
  | SurfaceVolumeSource
  | SurfaceInboxSource
  | SurfaceMediaSource;

export interface SurfaceChunkRef {
  scope: SurfaceScope;
  chunk_id: string;
}

/** A document's chunk whose text the node shows. */
export interface SurfaceTextSource {
  document: SurfaceChunkRef;
  /** The revision the runtime read; leave it out to read the chunk again. */
  revision?: number;
}

/** A read-only SQL Memory query a table takes its rows from. */
export interface SurfaceRowSource {
  sql: { scope: SurfaceScope; query: string };
  /** When the runtime ran it; leave it out to run it again. */
  read_at?: string;
}

export interface SurfaceClipFile {
  src: SurfaceSource;
  type?: "video/mp4" | "video/webm" | "audio/mp4" | "audio/webm" | "audio/mpeg" | "audio/ogg" | "audio/wav";
}

export interface SurfaceCaptions {
  /** A WebVTT file. */
  src: SurfaceSource;
  lang: string;
  label?: string;
  default?: boolean;
}

// ── What every node takes ──────────────────────────────────────────────────

export interface SurfaceNodeBase {
  /** 1 to 64 of `A-Z a-z 0-9 _ -`, unique in the tree. */
  id: string;
  /** What the page or a screen reader calls the node. On a type that shows no
   *  label of its own it only names a panel, for a node directly in a `tabs`. */
  label?: string;
  /** Counts only on the tree's root, of any type: it names the page, cut to
   *  200 characters. (A `card`, `section` or `dialog` shows its own.) */
  title?: string;
  motion?: SurfaceMotion;
  /** At most 2. */
  when?: SurfaceTrigger[];
  visible_to?: SurfaceAudience[];
  /** Written by the runtime when a person claims the node; never sent. */
  claimed_by?: string;
  claimed_at?: string;
}

interface Sized {
  size?: SurfaceSize;
}

interface Container extends SurfaceNodeBase {
  children?: SurfaceNode[];
}

interface SpacedContainer extends Container {
  /** Steps of the design's space unit, 0 to 12. */
  gap?: number;
  pad?: number;
}

// ── Layout ─────────────────────────────────────────────────────────────────

export interface SurfaceScreen extends SpacedContainer {
  type: "screen";
}

export interface SurfaceStack extends SpacedContainer {
  type: "stack";
}

export interface SurfaceRow extends SpacedContainer {
  type: "row";
}

export interface SurfaceGrid extends SpacedContainer {
  type: "grid";
  /** 1 to 6, default 2. */
  columns?: number;
}

export interface SurfaceCard extends SpacedContainer {
  type: "card";
  title?: string;
  style?: "flat" | "outlined" | "raised" | "filled";
}

/** A panel of a `tabs`: any node but a `sound`, with a `label` for its tab. */
export type SurfaceTabPanel = Exclude<SurfaceNode, SurfaceSound> & {
  label: string;
  /** Put it on the panel's content instead. */
  visible_to?: never;
};

export interface SurfaceTabs extends SurfaceNodeBase {
  type: "tabs";
  /** At most 12. */
  children?: SurfaceTabPanel[];
  /** The index of the panel shown first. */
  selected?: number;
  /** Declare `change` only to hear of a switch: its value is the index. */
  on?: Gestures<"change">;
}

export interface SurfaceSection extends Container {
  type: "section";
  title: string;
  open?: boolean;
}

export interface SurfaceDialog extends Container {
  type: "dialog";
  title?: string;
  open?: boolean;
  on?: Gestures<"dismiss">;
}

export interface SurfaceForm extends SpacedContainer {
  type: "form";
  submit_label?: string;
  /** `submit` sends an object of the inputs' `bind` keys. */
  on?: Gestures<"submit">;
}

export interface SurfaceDivider extends SurfaceNodeBase {
  type: "divider";
  /** Steps of the design's space unit, 0 to 12. */
  spacing?: number;
}

export interface SurfaceSpacer extends SurfaceNodeBase {
  type: "spacer";
  /** Steps of the design's space unit, 0 to 12, default 4. */
  size?: number;
}

// ── Content ────────────────────────────────────────────────────────────────

export interface SurfaceText extends SurfaceNodeBase, Sized {
  type: "text";
  text?: string;
  src?: SurfaceTextSource;
  tone?: OpenWord<"muted">;
  from?: Bound<"text">;
}

export interface SurfaceHeading extends SurfaceNodeBase, Sized {
  type: "heading";
  text?: string;
  /** 1 to 3, default 2. */
  level?: number;
  from?: Bound<"text">;
}

export interface SurfaceMarkdown extends SurfaceNodeBase {
  type: "markdown";
  text?: string;
  src?: SurfaceTextSource;
}

/** One of `src`, `svg`, `emoji` and `file`. */
export interface SurfaceImage extends SurfaceNodeBase {
  type: "image";
  src?: SurfaceSource;
  svg?: string;
  emoji?: string;
  /** A picture of the workspace, by its path. */
  file?: string;
  alt?: string;
  poster?: SurfaceSource;
  fit?: SurfaceFit;
  aspect?: SurfaceAspect;
  width?: SurfaceWidth;
  shape?: "rounded" | "circle";
  caption?: string;
}

export interface SurfaceGallery extends SurfaceNodeBase {
  type: "gallery";
  /** At most 60. */
  children?: SurfaceImage[];
  layout?: "grid" | "row";
  /** 1 to 6, default 3. */
  columns?: number;
  aspect?: SurfaceAspect;
}

interface Clip extends SurfaceNodeBase {
  /** One of `src` and `sources`. */
  src?: SurfaceSource;
  /** 1 to 3; the browser plays the first it can. */
  sources?: SurfaceClipFile[];
  controls?: boolean;
  autoplay?: boolean;
  loop?: boolean;
  muted?: boolean;
  /** Seconds. */
  start?: number;
  end?: number;
  fit?: SurfaceFit;
  aspect?: SurfaceAspect;
  /** Give each gesture its own event name. */
  on?: Gestures<"play" | "pause" | "seek" | "ended">;
}

export interface SurfaceVideo extends Clip {
  type: "video";
  poster?: SurfaceSource;
  /** At most 8. */
  captions?: SurfaceCaptions[];
}

export interface SurfaceAudio extends Clip {
  type: "audio";
}

/** Drawn as nothing; a {@link SurfaceSoundEffect} plays it. */
export interface SurfaceSound extends SurfaceNodeBase {
  type: "sound";
  src: SurfaceSource;
  /** 0 to 1, default 0.8. */
  volume?: number;
}

export interface SurfaceLottie extends SurfaceNodeBase {
  type: "lottie";
  src: SurfaceSource;
  autoplay?: boolean;
  loop?: boolean;
  /** 0.1 to 10, default 1. */
  speed?: number;
  fit?: SurfaceFit;
  aspect?: SurfaceAspect;
  width?: SurfaceWidth;
  on?: Gestures<"complete">;
}

export interface SurfaceProgress extends SurfaceNodeBase {
  type: "progress";
  value?: number;
  /** Default 1. */
  max?: number;
  from?: Bound<"value">;
}

export interface SurfaceBadge extends SurfaceNodeBase {
  type: "badge";
  text?: string;
  tone?: OpenWord<"good" | "warn" | "bad">;
  from?: Bound<"text">;
}

export interface SurfaceThinking extends SurfaceNodeBase {
  type: "thinking";
  text?: string;
}

export interface SurfaceToast extends SurfaceNodeBase {
  type: "toast";
  text?: string;
}

// ── Live data ──────────────────────────────────────────────────────────────

export interface SurfaceNumberFormat {
  /** 0 to 10. */
  decimals?: number;
  unit?: string;
  style?: "percent" | "compact";
}

export interface SurfaceStat extends SurfaceNodeBase {
  type: "stat";
  /** A number, or the text shown until the bound value arrives. */
  value?: number | string;
  delta?: number | string;
  /** Which way is good. */
  good?: "up" | "down";
  spark?: number[];
  format?: SurfaceNumberFormat;
  from?: Bound<"value" | "delta" | "spark">;
}

export interface SurfaceGauge extends SurfaceNodeBase {
  type: "gauge";
  value?: number | string;
  /** Default 0. */
  min?: number;
  /** Default 100. */
  max?: number;
  kind?: "radial" | "linear";
  /** Each runs up to its `to`, which climb. */
  bands?: { to: number; tone?: SurfaceTone }[];
  format?: SurfaceNumberFormat;
  from?: Bound<"value">;
}

export interface SurfaceClock extends SurfaceNodeBase {
  type: "clock";
  mode?: "time" | "countdown" | "elapsed";
  /** RFC 3339. A countdown or an elapsed clock needs it, or `from.at`. */
  at?: string;
  /** An IANA zone, such as `Europe/Kyiv`. */
  tz?: string;
  from?: Bound<"at">;
}

export interface SurfaceSeries {
  label?: string;
  /** A pointer to an array of the data, or the points themselves. */
  points: SurfacePointer | unknown[];
  tone?: SurfaceTone;
}

/** Its series name their data by pointer, so a chart takes no `from`. */
export interface SurfaceChart extends SurfaceNodeBase {
  type: "chart";
  kind?: "line" | "area" | "bar" | "sparkline";
  x?: { key?: string; type?: "time" | "category" | "number"; label?: string };
  y?: { key?: string; unit?: string; label?: string; min?: number; max?: number; decimals?: number };
  /** 1 to 8. */
  series: SurfaceSeries[];
  /** The last N points shown, 2 to 1000. */
  window?: number;
}

export interface SurfaceColumn {
  /** The row's field. */
  key: string;
  label?: string;
  align?: "start" | "center" | "end";
  format?: { decimals?: number; unit?: string; style?: "percent" | "compact" | "time" | "date" };
}

export interface SurfaceTable extends SurfaceNodeBase {
  type: "table";
  /** 1 to 24. */
  columns: SurfaceColumn[];
  rows?: unknown[];
  /** A query whose rows go to the data at `from.rows`, which it needs. */
  src?: SurfaceRowSource;
  row_key?: string;
  sort?: { key: string; dir?: "asc" | "desc" };
  /** 1 to 1000, default 50. */
  max_rows?: number;
  sortable?: boolean;
  /** Needs `row_key`. */
  selectable?: "single" | "multi";
  from?: Bound<"rows">;
  /** Only on a selectable table: the row's key, or an array of keys. */
  on?: Gestures<"select">;
}

export interface SurfacePlace {
  lat: number;
  lon: number;
}

export interface SurfaceMarker extends SurfacePlace {
  id: string;
  label?: string;
  tone?: SurfaceTone;
}

export interface SurfaceMap extends SurfaceNodeBase {
  type: "map";
  center?: SurfacePlace;
  /** 0 to 22. */
  zoom?: number;
  /** At most 500. */
  markers?: SurfaceMarker[];
  /** A pointer to an array of the data, or the places themselves. */
  trail?: SurfacePointer | unknown[];
  from?: Bound<"markers" | "center">;
}

export interface SurfaceListItem {
  key: string;
  title: string;
  subtitle?: string;
  badge?: string;
  /** At most 4. */
  actions?: { name: string; label: string; variant?: SurfaceVariant }[];
}

export interface SurfaceList extends SurfaceNodeBase {
  type: "list";
  /** At most 500. */
  items?: SurfaceListItem[];
  from?: Bound<"items">;
  /** `action` sends `{key, action}`. */
  on?: Gestures<"action">;
}

export interface SurfaceStepper extends SurfaceNodeBase {
  type: "stepper";
  /** 2 to 12 labels. */
  steps: string[];
  /** An index of `steps`. */
  current?: number;
  from?: Bound<"current">;
}

// ── Input ──────────────────────────────────────────────────────────────────

interface Input extends SurfaceNodeBase, Sized {
  /** The key the page keeps the value under, for `state` and a `form`. */
  bind?: string;
}

export interface SurfaceChoice extends SurfaceNodeBase, Sized {
  type: "choice";
  /** Any JSON; what `press` sends. */
  value: unknown;
  emoji?: string;
  selected?: boolean;
  disabled?: boolean;
  variant?: SurfaceVariant;
  on?: Gestures<"press">;
}

export interface SurfaceButton extends SurfaceNodeBase, Sized {
  type: "button";
  tone?: OpenWord<"primary">;
  disabled?: boolean;
  variant?: SurfaceVariant;
  on?: Gestures<"press">;
}

export interface SurfaceChoices extends Input {
  type: "choices";
  /** 1 to 100; each `value` any JSON. */
  options: { value: unknown; label?: string }[];
  multiple?: boolean;
  /** `segmented` takes at most 8 options and no `multiple`. */
  display?: "list" | "dropdown" | "segmented";
  on?: Gestures<"change">;
}

export interface SurfaceTextInput extends Input {
  type: "text_input";
  /** The text it starts with. */
  value?: string;
  placeholder?: string;
  /** 1 to 10000, default 2000. */
  max_length?: number;
  multiline?: boolean;
  /** 2 to 20, default 3. */
  rows?: number;
  on?: Gestures<"change" | "submit">;
}

export interface SurfaceNumberInput extends Input {
  type: "number_input";
  /** The number it starts with. */
  value?: number;
  min?: number;
  max?: number;
  /** Above 0. */
  step?: number;
  unit?: string;
  placeholder?: string;
  required?: boolean;
  on?: Gestures<"change" | "submit">;
}

export interface SurfaceDateInput extends Input {
  type: "date_input";
  mode?: "date" | "time" | "datetime";
  /** The date it starts with. This and the bounds are `YYYY-MM-DD`, `HH:MM`
   *  or `YYYY-MM-DDTHH:MM`, by `mode`. */
  value?: string;
  min?: string;
  max?: string;
  on?: Gestures<"change">;
}

export interface SurfaceSlider extends Input {
  type: "slider";
  /** Default 0. */
  min?: number;
  /** Default 100. */
  max?: number;
  step?: number;
  on?: Gestures<"change">;
}

export interface SurfaceToggle extends Input {
  type: "toggle";
  /** Whether it starts on. */
  value?: boolean;
  display?: "switch" | "checkbox";
  on?: Gestures<"change">;
}

export interface SurfaceRating extends Input {
  type: "rating";
  /** 3 to 10, default 5. */
  max?: number;
  value?: number;
  allow_half?: boolean;
  on?: Gestures<"change">;
}

/** The person's switch of the design's themes; its event is the runtime's. */
export interface SurfaceThemeSwitch extends SurfaceNodeBase, Sized {
  type: "theme_switch";
  /** 2 to 8 of `auto` and the design's themes. */
  themes: string[];
}

// ── Custom components ──────────────────────────────────────────────────────

/** A node drawn by the workspace's `components/<name>.js`. Its other props are
 *  the component's own; it holds no children and binds nothing. */
export interface SurfaceComponent {
  id: string;
  type: `x-${string}`;
  /** Event names of the component's choosing, with no reaction or effects. */
  on?: { [name: string]: { event: string; wake?: boolean } };
  children?: never;
  bind?: never;
  from?: never;
  visible_to?: SurfaceAudience[];
  [prop: string]: unknown;
}

// ── The tree ───────────────────────────────────────────────────────────────

/** Any node of a surface's tree, and so the tree: its root. */
export type SurfaceNode =
  | SurfaceScreen
  | SurfaceStack
  | SurfaceRow
  | SurfaceGrid
  | SurfaceCard
  | SurfaceTabs
  | SurfaceSection
  | SurfaceDialog
  | SurfaceForm
  | SurfaceDivider
  | SurfaceSpacer
  | SurfaceText
  | SurfaceHeading
  | SurfaceMarkdown
  | SurfaceImage
  | SurfaceGallery
  | SurfaceVideo
  | SurfaceAudio
  | SurfaceSound
  | SurfaceLottie
  | SurfaceProgress
  | SurfaceBadge
  | SurfaceThinking
  | SurfaceToast
  | SurfaceStat
  | SurfaceGauge
  | SurfaceClock
  | SurfaceChart
  | SurfaceTable
  | SurfaceMap
  | SurfaceList
  | SurfaceStepper
  | SurfaceChoice
  | SurfaceButton
  | SurfaceChoices
  | SurfaceTextInput
  | SurfaceNumberInput
  | SurfaceDateInput
  | SurfaceSlider
  | SurfaceToggle
  | SurfaceRating
  | SurfaceThemeSwitch
  | SurfaceComponent;

/** One operation of a patch, or of a prepared reaction (`then`). */
export type SurfacePatchOp =
  | { op: "replace"; id: string; node: SurfaceNode }
  | { op: "update"; id: string; props: SurfacePropsUpdate }
  | {
      op: "insert";
      parent: string;
      node: SurfaceNode;
      /** The end when left out. */
      index?: number;
    }
  | { op: "remove"; id: string };

/** The props an `update` sets, `null` removing one. The node's type is not
 *  known here, so only the reserved keys are checked. */
export interface SurfacePropsUpdate {
  id?: never;
  type?: never;
  children?: never;
  on?: { [gesture: string]: SurfaceHandler } | null;
  bind?: string | null;
  from?: { [prop: string]: SurfacePointer } | null;
  [prop: string]: unknown;
}
