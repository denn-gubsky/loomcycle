"""The UI tree of a FluidUI surface: what ``Surface op=open``, ``render`` and
``patch`` take, node by node (docs/fluidui/tree-and-catalog.md). Types only: a
node is a plain dict.

    from loomcycle.surface_tree import SurfaceNode

    tree: SurfaceNode = {"id": "q", "type": "heading", "text": "Ready?"}

``SurfaceNode`` is a union on ``type``. It names every prop the runtime checks
or the page reads, so a type checker reports a misspelt one, although the
runtime keeps a prop it does not know. Bounds (lengths, counts, ranges) are the
runtime's to check; the comments give those worth knowing. An optional prop is
left out, not ``None``: only a patch's ``update`` takes ``None``, to remove one.

A custom component's node (``x-<name>``) takes any prop, which no TypedDict can
say, so it is made by a call:

    SurfaceComponent({"id": "d", "type": "x-dial", "turns": 3})

tests/test_surface_tree_drift.py holds these to the runtime's own catalog.
"""

# Python 3.9 has no ``NotRequired``, so each node is two classes: a ``_…Kind``
# of what it needs, and the node itself (total=False) with the rest. Where a
# key is a Python keyword (``from``) the functional form names it.

from typing import Any, Dict, Literal, Mapping, NewType, Sequence, TypedDict, Union

# An RFC 6901 pointer into the surface's data model, such as "/score/home".
SurfacePointer = str

# Who sees a node of a shared surface: "owner", "participants", "viewers",
# "user:<id>" or "group:<id>".
SurfaceAudience = str

SurfaceTone = Literal["good", "warn", "bad", "muted", "accent"]
SurfaceVariant = Literal["primary", "secondary", "ghost", "danger"]
SurfaceSize = Literal["sm", "md", "lg"]
SurfaceAspect = Literal["1:1", "4:3", "3:2", "16:9", "21:9", "3:4", "9:16"]
SurfaceFit = Literal["contain", "cover"]
SurfaceWidth = Literal["xs", "sm", "md", "lg", "xl", "full"]
SurfaceScope = Literal["agent", "user", "tenant"]
SurfaceAttention = Literal["pulse", "shake", "glow"]


# ── Motion, effects and events ──────────────────────────────────────────────


class SurfaceMotion(TypedDict, total=False):
    enter: Literal["fade", "rise", "drop", "scale", "none"]
    # Played each time the value of cue changes; needs a cue.
    attention: SurfaceAttention
    # A value you change, or a pointer (a string starting with /).
    cue: Union[str, float, bool]
    loop: Literal["spin", "bob", "breathe", "none"]


class _MotionEffectKind(TypedDict):
    motion: str
    attention: SurfaceAttention


class SurfaceMotionEffect(_MotionEffectKind, total=False):
    """Draws the eye to the node ``motion`` names."""

    delay_ms: int  # 0 to 5000


class _SoundEffectKind(TypedDict):
    sound: str


class SurfaceSoundEffect(_SoundEffectKind, total=False):
    """Plays the ``sound`` node of this id."""

    volume: float  # 0 to 1; the node's own when left out
    delay_ms: int


class _LottieEffectKind(TypedDict):
    lottie: str


class SurfaceLottieEffect(_LottieEffectKind, total=False):
    """Plays the ``lottie`` node of this id, or a part of it."""

    # A marker's name, or [from, to] in frames.
    segment: Union[str, Sequence[float]]
    loop: bool
    speed: float
    delay_ms: int


class _LottieStopKind(TypedDict):
    lottie: str
    stop: Literal[True]


class SurfaceLottieStopEffect(_LottieStopKind, total=False):
    """Stops the ``lottie`` node of this id where it is."""

    delay_ms: int


SurfaceEffect = Union[SurfaceMotionEffect, SurfaceSoundEffect, SurfaceLottieEffect, SurfaceLottieStopEffect]


class SurfaceChangeTrigger(TypedDict):
    path: SurfacePointer
    on: Literal["change", "rise", "fall"]
    effects: Sequence[SurfaceEffect]  # 1 to 8


class SurfaceEqualsTrigger(TypedDict):
    path: SurfacePointer
    on: Literal["equals"]
    value: Union[str, float, bool]
    effects: Sequence[SurfaceEffect]


# Effects the page plays when a value of the data changes.
SurfaceTrigger = Union[SurfaceChangeTrigger, SurfaceEqualsTrigger]


class _HandlerKind(TypedDict):
    # The event sent: a-z, 0-9 and _, starting with a letter, at most 32.
    event: str


class SurfaceHandler(_HandlerKind, total=False):
    """One entry of a node's ``on``."""

    # Brings the agent back (channel events); else the event waits on input.
    wake: bool
    # A patch the runtime applies when the event fires.
    then: Sequence["SurfacePatchOp"]
    # Refused when the node changed since the person saw it.
    exclusive: bool
    # Claims the node for the first person.
    claim: bool
    effects: Sequence[SurfaceEffect]
    # Plays effects on the surface's other people's pages too.
    share: bool


class SurfaceOnPress(TypedDict, total=False):
    press: SurfaceHandler


class SurfaceOnChange(TypedDict, total=False):
    change: SurfaceHandler


class SurfaceOnChangeSubmit(TypedDict, total=False):
    change: SurfaceHandler
    submit: SurfaceHandler


class SurfaceOnSubmit(TypedDict, total=False):
    submit: SurfaceHandler


class SurfaceOnDismiss(TypedDict, total=False):
    dismiss: SurfaceHandler


class SurfaceOnClip(TypedDict, total=False):
    play: SurfaceHandler
    pause: SurfaceHandler
    seek: SurfaceHandler
    ended: SurfaceHandler


class SurfaceOnComplete(TypedDict, total=False):
    complete: SurfaceHandler


class SurfaceOnSelect(TypedDict, total=False):
    select: SurfaceHandler


class SurfaceOnAction(TypedDict, total=False):
    action: SurfaceHandler


# ── Media ───────────────────────────────────────────────────────────────────


class SurfaceFileSource(TypedDict):
    """A file of the workspace, read live."""

    file: str


class _Pinned(TypedDict, total=False):
    media: str  # the SHA-256 the runtime pinned the file under; it writes this
    duration_ms: int  # a pinned clip's length; the runtime writes this


class SurfaceChunkRef(TypedDict):
    scope: SurfaceScope
    chunk_id: str


class SurfaceVolumeRef(TypedDict):
    name: str
    path: str


class _DocumentSourceKind(TypedDict):
    document: SurfaceChunkRef


class SurfaceDocumentSource(_DocumentSourceKind, _Pinned, total=False):
    pass


class _VolumeSourceKind(TypedDict):
    volume: SurfaceVolumeRef


class SurfaceVolumeSource(_VolumeSourceKind, _Pinned, total=False):
    pass


class _InboxSourceKind(TypedDict):
    inbox: str


class SurfaceInboxSource(_InboxSourceKind, _Pinned, total=False):
    """A file of the run's inbox, by its path there."""


class _MediaSourceKind(TypedDict):
    media: str


class SurfaceMediaSource(_MediaSourceKind, total=False):
    """A file the tenant already holds, by its SHA-256."""

    duration_ms: int


# Where a picture, clip, sound or animation comes from: exactly one place.
SurfaceSource = Union[
    SurfaceFileSource, SurfaceDocumentSource, SurfaceVolumeSource, SurfaceInboxSource, SurfaceMediaSource
]


class _TextSourceKind(TypedDict):
    document: SurfaceChunkRef


class SurfaceTextSource(_TextSourceKind, total=False):
    """A document's chunk whose text the node shows."""

    revision: int  # the one the runtime read; leave it out to read again


class SurfaceQuery(TypedDict):
    scope: SurfaceScope
    query: str


class _RowSourceKind(TypedDict):
    sql: SurfaceQuery


class SurfaceRowSource(_RowSourceKind, total=False):
    """A read-only SQL Memory query a table takes its rows from."""

    read_at: str  # when the runtime ran it; leave it out to run it again


class _ClipFileKind(TypedDict):
    src: SurfaceSource


class SurfaceClipFile(_ClipFileKind, total=False):
    type: Literal["video/mp4", "video/webm", "audio/mp4", "audio/webm", "audio/mpeg", "audio/ogg", "audio/wav"]


class _CaptionsKind(TypedDict):
    src: SurfaceSource  # a WebVTT file
    lang: str


class SurfaceCaptions(_CaptionsKind, total=False):
    label: str
    default: bool


# ── What every node takes ───────────────────────────────────────────────────


class _Id(TypedDict):
    id: str  # 1 to 64 of A-Z a-z 0-9 _ -, unique in the tree


class _Untitled(TypedDict, total=False):
    # What the page or a screen reader calls the node. On a type that shows no
    # label of its own it only names a panel, for a node directly in a tabs,
    # which needs one.
    label: str
    motion: SurfaceMotion
    when: Sequence[SurfaceTrigger]  # at most 2
    visible_to: Sequence[SurfaceAudience]
    # Written by the runtime when a person claims the node; never sent.
    claimed_by: str
    claimed_at: str


class _Node(_Untitled, total=False):
    # Counts only on the tree's root, of any type: it names the page, cut to
    # 200 characters. (A card or dialog shows its own.)
    title: str


class _Sized(TypedDict, total=False):
    size: SurfaceSize


class _Container(_Node, total=False):
    children: Sequence["SurfaceNode"]


class _Spaced(_Container, total=False):
    # Steps of the design's space unit, 0 to 12.
    gap: int
    pad: int


class _Input(_Node, _Sized, total=False):
    # The key the page keeps the value under, for state and a form.
    bind: str


# ── Layout ──────────────────────────────────────────────────────────────────


class _ScreenKind(_Id):
    type: Literal["screen"]


class SurfaceScreen(_ScreenKind, _Spaced, total=False):
    pass


class _StackKind(_Id):
    type: Literal["stack"]


class SurfaceStack(_StackKind, _Spaced, total=False):
    pass


class _RowKind(_Id):
    type: Literal["row"]


class SurfaceRow(_RowKind, _Spaced, total=False):
    pass


class _GridKind(_Id):
    type: Literal["grid"]


class SurfaceGrid(_GridKind, _Spaced, total=False):
    columns: int  # 1 to 6, default 2


class _CardKind(_Id):
    type: Literal["card"]


class SurfaceCard(_CardKind, _Spaced, total=False):
    title: str
    style: Literal["flat", "outlined", "raised", "filled"]


class _TabsKind(_Id):
    type: Literal["tabs"]


class SurfaceTabs(_TabsKind, _Container, total=False):
    """Its children, at most 12, are its panels: each needs a ``label``, and
    none is a ``sound`` or takes ``visible_to`` (the types do not say so)."""

    selected: int  # the index of the panel shown first
    # Declare change only to hear of a switch: its value is the index.
    on: SurfaceOnChange


class _SectionKind(_Id):
    type: Literal["section"]
    title: str


class SurfaceSection(_SectionKind, _Untitled, total=False):
    children: Sequence["SurfaceNode"]
    open: bool


class _DialogKind(_Id):
    type: Literal["dialog"]


class SurfaceDialog(_DialogKind, _Container, total=False):
    title: str
    open: bool
    on: SurfaceOnDismiss


class _FormKind(_Id):
    type: Literal["form"]


class SurfaceForm(_FormKind, _Spaced, total=False):
    submit_label: str
    on: SurfaceOnSubmit  # sends an object of the inputs' bind keys


class _DividerKind(_Id):
    type: Literal["divider"]


class SurfaceDivider(_DividerKind, _Node, total=False):
    spacing: int  # steps, 0 to 12


class _SpacerKind(_Id):
    type: Literal["spacer"]


class SurfaceSpacer(_SpacerKind, _Node, total=False):
    size: int  # steps, 0 to 12, default 4


# ── Content ─────────────────────────────────────────────────────────────────

_FromText = TypedDict("_FromText", {"from": "SurfaceFromText"}, total=False)
_FromValue = TypedDict("_FromValue", {"from": "SurfaceFromValue"}, total=False)


class SurfaceFromText(TypedDict, total=False):
    text: SurfacePointer


class SurfaceFromValue(TypedDict, total=False):
    value: SurfacePointer


class _TextKind(_Id):
    type: Literal["text"]


class SurfaceText(_TextKind, _Node, _Sized, _FromText, total=False):
    text: str
    src: SurfaceTextSource
    tone: str  # "muted"; any other is drawn plain


class _HeadingKind(_Id):
    type: Literal["heading"]


class SurfaceHeading(_HeadingKind, _Node, _Sized, _FromText, total=False):
    text: str
    level: int  # 1 to 3, default 2


class _MarkdownKind(_Id):
    type: Literal["markdown"]


class SurfaceMarkdown(_MarkdownKind, _Node, total=False):
    text: str
    src: SurfaceTextSource


class _ImageKind(_Id):
    type: Literal["image"]


class SurfaceImage(_ImageKind, _Node, total=False):
    """Shows one of ``src``, ``svg``, ``emoji`` and ``file``."""

    src: SurfaceSource
    svg: str
    emoji: str
    file: str  # a picture of the workspace, by its path
    alt: str
    poster: SurfaceSource
    fit: SurfaceFit
    aspect: SurfaceAspect
    width: SurfaceWidth
    shape: Literal["rounded", "circle"]
    caption: str


class _GalleryKind(_Id):
    type: Literal["gallery"]


class SurfaceGallery(_GalleryKind, _Node, total=False):
    children: Sequence[SurfaceImage]  # at most 60
    layout: Literal["grid", "row"]
    columns: int  # 1 to 6, default 3
    aspect: SurfaceAspect


class _Clip(_Node, total=False):
    # One of src and sources (1 to 3; the browser plays the first it can).
    src: SurfaceSource
    sources: Sequence[SurfaceClipFile]
    controls: bool
    autoplay: bool
    loop: bool
    muted: bool
    start: float  # seconds
    end: float
    fit: SurfaceFit
    aspect: SurfaceAspect
    on: SurfaceOnClip  # give each gesture its own event name


class _VideoKind(_Id):
    type: Literal["video"]


class SurfaceVideo(_VideoKind, _Clip, total=False):
    poster: SurfaceSource
    captions: Sequence[SurfaceCaptions]  # at most 8


class _AudioKind(_Id):
    type: Literal["audio"]


class SurfaceAudio(_AudioKind, _Clip, total=False):
    pass


class _SoundKind(_Id):
    type: Literal["sound"]
    src: SurfaceSource


class SurfaceSound(_SoundKind, _Node, total=False):
    """Drawn as nothing; a ``SurfaceSoundEffect`` plays it."""

    volume: float  # 0 to 1, default 0.8


class _LottieKind(_Id):
    type: Literal["lottie"]
    src: SurfaceSource


class SurfaceLottie(_LottieKind, _Node, total=False):
    autoplay: bool
    loop: bool
    speed: float  # 0.1 to 10, default 1
    fit: SurfaceFit
    aspect: SurfaceAspect
    width: SurfaceWidth
    on: SurfaceOnComplete


class _ProgressKind(_Id):
    type: Literal["progress"]


class SurfaceProgress(_ProgressKind, _Node, _FromValue, total=False):
    value: float
    max: float  # default 1


class _BadgeKind(_Id):
    type: Literal["badge"]


class SurfaceBadge(_BadgeKind, _Node, _FromText, total=False):
    text: str
    tone: str  # "good", "warn" or "bad"; any other is drawn plain


class _ThinkingKind(_Id):
    type: Literal["thinking"]


class SurfaceThinking(_ThinkingKind, _Node, total=False):
    text: str


class _ToastKind(_Id):
    type: Literal["toast"]


class SurfaceToast(_ToastKind, _Node, total=False):
    text: str


# ── Live data ───────────────────────────────────────────────────────────────


class SurfaceNumberFormat(TypedDict, total=False):
    decimals: int  # 0 to 10
    unit: str
    style: Literal["percent", "compact"]


class SurfaceFromStat(TypedDict, total=False):
    value: SurfacePointer
    delta: SurfacePointer
    spark: SurfacePointer


_FromStat = TypedDict("_FromStat", {"from": SurfaceFromStat}, total=False)


class _StatKind(_Id):
    type: Literal["stat"]


class SurfaceStat(_StatKind, _Node, _FromStat, total=False):
    # A number, or the text shown until the bound value arrives.
    value: Union[float, str]
    delta: Union[float, str]
    good: Literal["up", "down"]  # which way is good
    spark: Sequence[float]
    format: SurfaceNumberFormat


class _BandKind(TypedDict):
    to: float


class SurfaceBand(_BandKind, total=False):
    tone: SurfaceTone


class _GaugeKind(_Id):
    type: Literal["gauge"]


class SurfaceGauge(_GaugeKind, _Node, _FromValue, total=False):
    value: Union[float, str]
    min: float  # default 0
    max: float  # default 100
    kind: Literal["radial", "linear"]
    bands: Sequence[SurfaceBand]  # each runs up to its to, which climb
    format: SurfaceNumberFormat


class SurfaceFromClock(TypedDict, total=False):
    at: SurfacePointer


_FromClock = TypedDict("_FromClock", {"from": SurfaceFromClock}, total=False)


class _ClockKind(_Id):
    type: Literal["clock"]


class SurfaceClock(_ClockKind, _Node, _FromClock, total=False):
    mode: Literal["time", "countdown", "elapsed"]
    # RFC 3339. A countdown or an elapsed clock needs it, or from.at.
    at: str
    tz: str  # an IANA zone, such as Europe/Kyiv


class SurfaceXAxis(TypedDict, total=False):
    key: str
    type: Literal["time", "category", "number"]
    label: str


class SurfaceYAxis(TypedDict, total=False):
    key: str
    unit: str
    label: str
    min: float
    max: float
    decimals: int


class _SeriesKind(TypedDict):
    # A pointer to an array of the data, or the points themselves.
    points: Union[SurfacePointer, Sequence[Any]]


class SurfaceSeries(_SeriesKind, total=False):
    label: str
    tone: SurfaceTone


class _ChartKind(_Id):
    type: Literal["chart"]
    series: Sequence[SurfaceSeries]  # 1 to 8


class SurfaceChart(_ChartKind, _Node, total=False):
    """Its series name their data by pointer, so a chart takes no ``from``."""

    kind: Literal["line", "area", "bar", "sparkline"]
    x: SurfaceXAxis
    y: SurfaceYAxis
    window: int  # the last N points shown, 2 to 1000


class SurfaceColumnFormat(TypedDict, total=False):
    decimals: int
    unit: str
    style: Literal["percent", "compact", "time", "date"]


class _ColumnKind(TypedDict):
    key: str  # the row's field


class SurfaceColumn(_ColumnKind, total=False):
    label: str
    align: Literal["start", "center", "end"]
    format: SurfaceColumnFormat


class _SortKind(TypedDict):
    key: str


class SurfaceSort(_SortKind, total=False):
    dir: Literal["asc", "desc"]


class SurfaceFromTable(TypedDict, total=False):
    rows: SurfacePointer


_FromTable = TypedDict("_FromTable", {"from": SurfaceFromTable}, total=False)


class _TableKind(_Id):
    type: Literal["table"]
    columns: Sequence[SurfaceColumn]  # 1 to 24


class SurfaceTable(_TableKind, _Node, _FromTable, total=False):
    rows: Sequence[Any]
    # A query whose rows go to the data at from.rows, which it needs.
    src: SurfaceRowSource
    row_key: str
    sort: SurfaceSort
    max_rows: int  # 1 to 1000, default 50
    sortable: bool
    selectable: Literal["single", "multi"]  # needs row_key
    # Only on a selectable table: the row's key, or an array of keys.
    on: SurfaceOnSelect


class SurfacePlace(TypedDict):
    lat: float
    lon: float


class _MarkerKind(SurfacePlace):
    id: str


class SurfaceMarker(_MarkerKind, total=False):
    label: str
    tone: SurfaceTone


class SurfaceFromMap(TypedDict, total=False):
    markers: SurfacePointer
    center: SurfacePointer


_FromMap = TypedDict("_FromMap", {"from": SurfaceFromMap}, total=False)


class _MapKind(_Id):
    type: Literal["map"]


class SurfaceMap(_MapKind, _Node, _FromMap, total=False):
    center: SurfacePlace
    zoom: int  # 0 to 22
    markers: Sequence[SurfaceMarker]  # at most 500
    # A pointer to an array of the data, or the places themselves.
    trail: Union[SurfacePointer, Sequence[Any]]


class _ItemActionKind(TypedDict):
    name: str
    label: str


class SurfaceItemAction(_ItemActionKind, total=False):
    variant: SurfaceVariant


class _ListItemKind(TypedDict):
    key: str
    title: str


class SurfaceListItem(_ListItemKind, total=False):
    subtitle: str
    badge: str
    actions: Sequence[SurfaceItemAction]  # at most 4


class SurfaceFromList(TypedDict, total=False):
    items: SurfacePointer


_FromList = TypedDict("_FromList", {"from": SurfaceFromList}, total=False)


class _ListKind(_Id):
    type: Literal["list"]


class SurfaceList(_ListKind, _Node, _FromList, total=False):
    items: Sequence[SurfaceListItem]  # at most 500
    on: SurfaceOnAction  # sends {"key", "action"}


class SurfaceFromStepper(TypedDict, total=False):
    current: SurfacePointer


_FromStepper = TypedDict("_FromStepper", {"from": SurfaceFromStepper}, total=False)


class _StepperKind(_Id):
    type: Literal["stepper"]
    steps: Sequence[str]  # 2 to 12 labels


class SurfaceStepper(_StepperKind, _Node, _FromStepper, total=False):
    current: int  # an index of steps


# ── Input ───────────────────────────────────────────────────────────────────


class _ChoiceKind(_Id):
    type: Literal["choice"]
    value: Any  # any JSON; what press sends


class SurfaceChoice(_ChoiceKind, _Node, _Sized, total=False):
    emoji: str
    selected: bool
    disabled: bool
    variant: SurfaceVariant
    on: SurfaceOnPress


class _ButtonKind(_Id):
    type: Literal["button"]


class SurfaceButton(_ButtonKind, _Node, _Sized, total=False):
    tone: str  # "primary"; any other is drawn plain
    disabled: bool
    variant: SurfaceVariant
    on: SurfaceOnPress


class _OptionKind(TypedDict):
    value: Any  # any JSON


class SurfaceOption(_OptionKind, total=False):
    label: str


class _ChoicesKind(_Id):
    type: Literal["choices"]
    options: Sequence[SurfaceOption]  # 1 to 100


class SurfaceChoices(_ChoicesKind, _Input, total=False):
    multiple: bool
    # segmented takes at most 8 options and no multiple.
    display: Literal["list", "dropdown", "segmented"]
    on: SurfaceOnChange


class _TextInputKind(_Id):
    type: Literal["text_input"]


class SurfaceTextInput(_TextInputKind, _Input, total=False):
    value: str  # the text it starts with
    placeholder: str
    max_length: int  # 1 to 10000, default 2000
    multiline: bool
    rows: int  # 2 to 20, default 3
    on: SurfaceOnChangeSubmit


class _NumberInputKind(_Id):
    type: Literal["number_input"]


class SurfaceNumberInput(_NumberInputKind, _Input, total=False):
    value: float  # the number it starts with
    min: float
    max: float
    step: float  # above 0
    unit: str
    placeholder: str
    required: bool
    on: SurfaceOnChangeSubmit


class _DateInputKind(_Id):
    type: Literal["date_input"]


class SurfaceDateInput(_DateInputKind, _Input, total=False):
    mode: Literal["date", "time", "datetime"]
    # The date it starts with. This and the bounds are YYYY-MM-DD, HH:MM or
    # YYYY-MM-DDTHH:MM, by mode.
    value: str
    min: str
    max: str
    on: SurfaceOnChange


class _SliderKind(_Id):
    type: Literal["slider"]


class SurfaceSlider(_SliderKind, _Input, total=False):
    min: float  # default 0
    max: float  # default 100
    step: float
    on: SurfaceOnChange


class _ToggleKind(_Id):
    type: Literal["toggle"]


class SurfaceToggle(_ToggleKind, _Input, total=False):
    value: bool  # whether it starts on
    display: Literal["switch", "checkbox"]
    on: SurfaceOnChange


class _RatingKind(_Id):
    type: Literal["rating"]


class SurfaceRating(_RatingKind, _Input, total=False):
    max: int  # 3 to 10, default 5
    value: float
    allow_half: bool
    on: SurfaceOnChange


class _ThemeSwitchKind(_Id):
    type: Literal["theme_switch"]
    themes: Sequence[str]  # 2 to 8 of "auto" and the design's themes


class SurfaceThemeSwitch(_ThemeSwitchKind, _Node, _Sized, total=False):
    """The person's switch of the design's themes; its event is the runtime's."""


# ── The tree ────────────────────────────────────────────────────────────────

# A node drawn by the workspace's components/<name>.js: id, a type "x-<name>",
# an optional on ({name: {"event", "wake"}}) and visible_to, and any props of
# its own. It holds no children, bind or from.
SurfaceComponent = NewType("SurfaceComponent", Dict[str, Any])

# Any node of a surface's tree, and so the tree: its root.
SurfaceNode = Union[
    SurfaceScreen,
    SurfaceStack,
    SurfaceRow,
    SurfaceGrid,
    SurfaceCard,
    SurfaceTabs,
    SurfaceSection,
    SurfaceDialog,
    SurfaceForm,
    SurfaceDivider,
    SurfaceSpacer,
    SurfaceText,
    SurfaceHeading,
    SurfaceMarkdown,
    SurfaceImage,
    SurfaceGallery,
    SurfaceVideo,
    SurfaceAudio,
    SurfaceSound,
    SurfaceLottie,
    SurfaceProgress,
    SurfaceBadge,
    SurfaceThinking,
    SurfaceToast,
    SurfaceStat,
    SurfaceGauge,
    SurfaceClock,
    SurfaceChart,
    SurfaceTable,
    SurfaceMap,
    SurfaceList,
    SurfaceStepper,
    SurfaceChoice,
    SurfaceButton,
    SurfaceChoices,
    SurfaceTextInput,
    SurfaceNumberInput,
    SurfaceDateInput,
    SurfaceSlider,
    SurfaceToggle,
    SurfaceRating,
    SurfaceThemeSwitch,
    SurfaceComponent,
]


class SurfaceReplaceOp(TypedDict):
    op: Literal["replace"]
    id: str
    node: SurfaceNode


class SurfaceUpdateOp(TypedDict):
    op: Literal["update"]
    id: str
    # The props it sets, None removing one; not id, type or children. The
    # node's type is not known here, so they are not checked.
    props: Mapping[str, Any]


class _InsertOpKind(TypedDict):
    op: Literal["insert"]
    parent: str
    node: SurfaceNode


class SurfaceInsertOp(_InsertOpKind, total=False):
    index: int  # the end when left out


class SurfaceRemoveOp(TypedDict):
    op: Literal["remove"]
    id: str


# One operation of a patch, or of a prepared reaction (then).
SurfacePatchOp = Union[SurfaceReplaceOp, SurfaceUpdateOp, SurfaceInsertOp, SurfaceRemoveOp]
