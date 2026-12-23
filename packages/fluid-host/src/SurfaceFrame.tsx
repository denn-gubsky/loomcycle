import {
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type CSSProperties,
  type ReactNode,
} from "react";
import type { LoomcycleClient } from "@loomcycle/client";
import { holdLease } from "./lease";
import {
  clampHeight,
  contextMessage,
  hostTokens,
  parsePageMessage,
  visibilityMessage,
  type ClientMessage,
  type ColorScheme,
  type HostContext,
  type HostTokens,
} from "./protocol";

/** The part of a `@loomcycle/client` connection the frame uses. A
 *  `LoomcycleClient` fits as it is. `getExposure` is optional: with it, and
 *  no `role` prop, the frame reads the person's role on the page. */
export type SurfaceFrameClient = Pick<
  LoomcycleClient,
  "exposureFrame" | "leaseExposure" | "releaseExposureLease"
> &
  Partial<Pick<LoomcycleClient, "getExposure">>;

/** The person's role on a surface (RFC IH §6.1): its `owner` (the run's
 *  user), or a member it was shared with, a `participant` (sees and acts) or
 *  a `viewer` (sees only; the page draws its controls off). */
export type SurfaceRole = "owner" | "participant" | "viewer";

/** Where a failure happened: taking or renewing the lease, or minting the
 *  frame path. */
export type SurfaceFrameErrorStage = "lease" | "frame";

export interface SurfaceFrameLease {
  /** The lease's length in seconds, renewed at half of it. Default 300. The
   *  server's bound is `workspace.expose.max_lease_s`. */
  ttlS?: number;
  /** End the lease when the last frame of this page unmounts. Default true.
   *  The server ends a lease for every client at once, so pass false when
   *  another device or tab of the same user may pin the page too. */
  releaseOnUnmount?: boolean;
}

export interface SurfaceFrameProps {
  /** The connection that mints the frame path and holds the lease. It must
   *  send the page's own user's bearer in the `Authorization` header. */
  client: SurfaceFrameClient;
  /** The server's base URL, the same one the client was made with. */
  baseUrl: string;
  /** The page to show. Give this or `surface`. */
  exposureId?: string;
  /** The `surface` event's payload (`SurfaceInfo`); only `exposure_id` is read. */
  surface?: { exposure_id: string };

  /** The person's role on the page, when the host knows it (from
   *  `listExposures({ shared: true })`, say). Without it, and with a client
   *  that has `getExposure`, the frame reads it. It is the host's to show
   *  ("Shared by A, viewer"): the page learns its own role from the server,
   *  and the server, not this prop, decides what a person may do. */
  role?: SurfaceRole;

  /** The page's theme. Default: the browser's `prefers-color-scheme`, live. */
  colorScheme?: ColorScheme;
  /** A BCP 47 tag. Default: the browser's language. */
  locale?: string;
  /** Default: the browser's `prefers-reduced-motion`, live. */
  reducedMotion?: boolean;
  /** Whether the page's sounds are off: the choice kept from `onMuted`. The
   *  person may change it on the page, which holds until this prop changes.
   *  Default: the page's own, on. */
  muted?: boolean;
  /** The host's design tokens, name → CSS value (`accent`, `bg`, `fg`, …). */
  tokens?: HostTokens;

  /** A number is a fixed height in pixels; `"auto"` follows the height the
   *  page asks for, inside `minHeight` and `maxHeight`; `"fill"` takes the
   *  container's height. Default `"auto"`. */
  height?: number | "auto" | "fill";
  /** The bounds a page's `size` is clamped to. Defaults 80 and 2000. */
  minHeight?: number;
  maxHeight?: number;

  /** Keep the frame mounted and loaded, but tell the page it is off screen,
   *  hide it and take it out of the tab order. */
  hidden?: boolean;

  /** Hold the page's lease while mounted. Default on; `false` takes none
   *  (the frame then lasts ten minutes). */
  lease?: boolean | SurfaceFrameLease;

  /** The frame's accessible name. Default: the page's own title, else "Surface". */
  title?: string;
  className?: string;
  style?: CSSProperties;
  /** Drawn in place of the frame until its path is minted, and after a mint
   *  that failed. */
  fallback?: ReactNode;

  /** The page listens; it has been sent the context. */
  onReady?: () => void;
  /** The tree root's title, plain text of at most 200 characters. */
  onTitle?: (title: string) => void;
  /** The page changed while it was told hidden; once per hidden period. */
  onAttention?: () => void;
  /** The person turned the page's sounds off or on; keep it for this surface
   *  and pass it as `muted` the next time. */
  onMuted?: (muted: boolean) => void;
  /** The height the page wants, already clamped to the bounds. */
  onSize?: (height: number) => void;
  /** The person's role on the page, once known: the `role` prop, or what
   *  the frame read. A read that failed reports nothing (the frame's own
   *  mint reports a page that cannot be reached). */
  onRole?: (role: SurfaceRole) => void;
  onError?: (err: unknown, stage: SurfaceFrameErrorStage) => void;
}

const DEFAULT_MIN_HEIGHT = 80;
const DEFAULT_MAX_HEIGHT = 2000;
const DEFAULT_LEASE_TTL_S = 300;

/** useMedia follows a media query; false where there is no `matchMedia`. */
function useMedia(query: string): boolean {
  const [matches, setMatches] = useState(
    () => typeof matchMedia === "function" && matchMedia(query).matches,
  );
  useEffect(() => {
    if (typeof matchMedia !== "function") return;
    const mq = matchMedia(query);
    const onChange = () => setMatches(mq.matches);
    onChange();
    mq.addEventListener("change", onChange);
    return () => mq.removeEventListener("change", onChange);
  }, [query]);
  return matches;
}

/** useLatest keeps the newest value where an effect that must not re-run can
 *  read it. */
function useLatest<T>(value: T): { readonly current: T } {
  const ref = useRef(value);
  useLayoutEffect(() => {
    ref.current = value;
  });
  return ref;
}

/**
 * SurfaceFrame embeds one loomcycle FluidUI surface.
 *
 * It mints a frame path for the page, holds the page's lease while mounted,
 * draws the page in an `<iframe sandbox="allow-scripts">` (never
 * `allow-same-origin`, so the page runs in an opaque origin and reaches
 * nothing of the host's), and speaks the client half of the `fluidHost: 1`
 * protocol. From the page it takes only `ready`, `size`, `title`,
 * `attention` and `mute`, each as data.
 */
export function SurfaceFrame(props: SurfaceFrameProps) {
  const {
    client,
    baseUrl,
    colorScheme,
    locale,
    reducedMotion,
    tokens,
    height = "auto",
    minHeight = DEFAULT_MIN_HEIGHT,
    maxHeight = DEFAULT_MAX_HEIGHT,
    hidden = false,
    lease = true,
    title,
    className,
    style,
    fallback = null,
  } = props;
  const exposureId = props.exposureId ?? props.surface?.exposure_id ?? "";

  const leaseOn = lease !== false;
  const leaseOpts = typeof lease === "object" ? lease : undefined;
  const leaseTtlS = leaseOpts?.ttlS ?? DEFAULT_LEASE_TTL_S;
  const releaseOnUnmount = leaseOpts?.releaseOnUnmount ?? true;

  const callbacks = useLatest({
    onReady: props.onReady,
    onTitle: props.onTitle,
    onAttention: props.onAttention,
    onMuted: props.onMuted,
    onSize: props.onSize,
    onRole: props.onRole,
    onError: props.onError,
  });
  const bounds = useLatest({ minHeight, maxHeight });

  const wrapRef = useRef<HTMLDivElement>(null);
  const frameRef = useRef<HTMLIFrameElement>(null);

  // The lease. Taken before the frame is minted is not required: the frame's
  // capability is checked against the live lease on each request.
  useEffect(() => {
    if (!exposureId || !leaseOn) return;
    return holdLease(client, exposureId, {
      ttlS: leaseTtlS,
      release: releaseOnUnmount,
      onError: (err) => callbacks.current.onError?.(err, "lease"),
    });
  }, [client, exposureId, leaseOn, leaseTtlS, releaseOnUnmount, callbacks]);

  // The frame path. It carries a capability, so it is kept in state and in
  // the frame's `src` only: never logged, never handed to a callback.
  const [frame, setFrame] = useState<{ id: string; src: string } | null>(null);
  useEffect(() => {
    if (!exposureId) return;
    const ac = new AbortController();
    client.exposureFrame(exposureId, { signal: ac.signal }).then(
      (f) => {
        if (ac.signal.aborted) return;
        setFrame({ id: exposureId, src: baseUrl.replace(/\/+$/, "") + f.frame_path });
      },
      (err: unknown) => {
        if (ac.signal.aborted) return;
        setFrame(null);
        callbacks.current.onError?.(err, "frame");
      },
    );
    return () => ac.abort();
  }, [client, baseUrl, exposureId, callbacks]);
  const src = frame && frame.id === exposureId ? frame.src : null;

  // The person's role: the prop, else read once per page. A member's read
  // names their role. The owner's names none, but so does an older
  // server's answer to a member: the owner is told apart by what only the
  // owner reads, the run and the workspace, which the server blanks for a
  // member. An answer that shows neither leaves the role unknown.
  const roleProp = props.role;
  const [readRole, setReadRole] = useState<{ id: string; role: SurfaceRole } | null>(null);
  const canRead = typeof client.getExposure === "function";
  useEffect(() => {
    if (!exposureId || roleProp || !canRead) return;
    const ac = new AbortController();
    client.getExposure!(exposureId, { signal: ac.signal }).then(
      (st) => {
        if (ac.signal.aborted) return;
        const { role: r, run_id: run, workspace: ws } = st as {
          role?: unknown;
          run_id?: unknown;
          workspace?: unknown;
        };
        let role: SurfaceRole | null = null;
        if (r === "participant" || r === "viewer") role = r;
        else if (r === undefined && ((typeof run === "string" && run) || (typeof ws === "string" && ws))) role = "owner";
        if (role) setReadRole({ id: exposureId, role });
      },
      () => {},
    );
    return () => ac.abort();
  }, [client, exposureId, roleProp, canRead]);
  const role: SurfaceRole | undefined =
    roleProp ?? (readRole && readRole.id === exposureId ? readRole.role : undefined);
  useEffect(() => {
    if (role) callbacks.current.onRole?.(role);
  }, [role, callbacks]);

  // What the context is made of.
  const prefersDark = useMedia("(prefers-color-scheme: dark)");
  const prefersReduced = useMedia("(prefers-reduced-motion: reduce)");
  const [box, setBox] = useState({ width: 0, height: 0 });
  useEffect(() => {
    const el = frameRef.current;
    if (!el || !src) return;
    const measure = () => {
      const next = { width: Math.round(el.clientWidth), height: Math.round(el.clientHeight) };
      setBox((prev) => (prev.width === next.width && prev.height === next.height ? prev : next));
    };
    measure();
    if (typeof ResizeObserver !== "function") return;
    const ro = new ResizeObserver(measure);
    ro.observe(el);
    return () => ro.disconnect();
  }, [src]);

  // The host's choice, and the person's since: a context is sent again for
  // any change in it, and must not undo what they pressed.
  const [muted, setMuted] = useState(props.muted);
  useEffect(() => setMuted(props.muted), [props.muted, exposureId]);

  const context: HostContext = {
    color_scheme: colorScheme ?? (prefersDark ? "dark" : "light"),
    locale: locale ?? (typeof navigator !== "undefined" ? navigator.language : "") ?? "",
    width: box.width,
    height: box.height,
    reduced_motion: reducedMotion ?? prefersReduced,
  };
  const sentTokens = hostTokens(tokens);
  if (muted !== undefined) context.muted = muted;
  if (sentTokens) context.tokens = sentTokens;
  const contextKey = JSON.stringify(context);

  // On screen: in the viewport, in a visible document, and not marked hidden.
  const [intersecting, setIntersecting] = useState(true);
  const [docVisible, setDocVisible] = useState(
    () => typeof document === "undefined" || document.visibilityState !== "hidden",
  );
  useEffect(() => {
    const el = wrapRef.current;
    if (!el || typeof IntersectionObserver !== "function") return;
    const io = new IntersectionObserver((entries) => {
      const last = entries[entries.length - 1];
      if (last) setIntersecting(last.isIntersecting);
    });
    io.observe(el);
    return () => io.disconnect();
  }, []);
  useEffect(() => {
    const onChange = () => setDocVisible(document.visibilityState !== "hidden");
    onChange();
    document.addEventListener("visibilitychange", onChange);
    return () => document.removeEventListener("visibilitychange", onChange);
  }, []);
  const visible = !hidden && intersecting && docVisible;

  // The channel. `ready` is the page saying it listens; nothing is sent
  // before it, and a page that loads again (a new `ready`) is told everything
  // again.
  const ready = useRef(false);
  const sent = useRef<{ context?: string; visible?: boolean }>({});
  const latest = useLatest({ context, contextKey, visible });

  const post = (msg: ClientMessage) => {
    // "*" because the page's origin is opaque. The message holds no secret.
    frameRef.current?.contentWindow?.postMessage(msg, "*");
  };
  const flush = (force: boolean) => {
    if (!ready.current) return;
    const now = latest.current;
    if (force || sent.current.context !== now.contextKey) {
      sent.current.context = now.contextKey;
      post(contextMessage(now.context));
    }
    if (force || sent.current.visible !== now.visible) {
      sent.current.visible = now.visible;
      post(visibilityMessage(now.visible));
    }
  };
  const flushRef = useLatest(flush);

  useEffect(() => {
    ready.current = false;
    sent.current = {};
  }, [src]);

  useEffect(() => {
    flushRef.current(false);
  }, [contextKey, visible, flushRef]);

  const [autoHeight, setAutoHeight] = useState<number | null>(null);
  const [pageTitle, setPageTitle] = useState("");
  useEffect(() => {
    setAutoHeight(null);
    setPageTitle("");
  }, [exposureId]);

  useEffect(() => {
    const onMessage = (event: MessageEvent) => {
      const win = frameRef.current?.contentWindow;
      // Only the frame's own window speaks for the page. A sandboxed page's
      // origin is "null", so the source is the one thing to check.
      if (!win || event.source !== win) return;
      const msg = parsePageMessage(event.data);
      if (!msg) return;
      switch (msg.type) {
        case "ready":
          ready.current = true;
          flushRef.current(true);
          callbacks.current.onReady?.();
          break;
        case "size": {
          const h = clampHeight(msg.height, bounds.current.minHeight, bounds.current.maxHeight);
          setAutoHeight(h);
          callbacks.current.onSize?.(h);
          break;
        }
        case "title":
          setPageTitle(msg.title);
          callbacks.current.onTitle?.(msg.title);
          break;
        case "attention":
          callbacks.current.onAttention?.();
          break;
        case "mute":
          setMuted(msg.muted);
          callbacks.current.onMuted?.(msg.muted);
          break;
      }
    };
    window.addEventListener("message", onMessage);
    return () => window.removeEventListener("message", onMessage);
  }, [bounds, callbacks, flushRef]);

  let frameHeight: string;
  if (typeof height === "number") frameHeight = `${height}px`;
  else if (height === "fill") frameHeight = "100%";
  else frameHeight = `${clampHeight(autoHeight ?? minHeight, minHeight, maxHeight)}px`;

  return (
    <div
      ref={wrapRef}
      className={className}
      style={style}
      data-fluid-host=""
      data-state={src ? "live" : "pending"}
      data-role={role}
      data-hidden={hidden ? "" : undefined}
    >
      {src ? (
        <iframe
          ref={frameRef}
          src={src}
          // The whole of the page's containment: scripts, and nothing else.
          // With allow-same-origin the page would run in the server's origin.
          sandbox="allow-scripts"
          // For the page's videos, and nothing else of the browser's. Where a
          // sandboxed frame may not go full screen (Firefox, Safari) a video
          // plays in the page.
          allow="fullscreen; picture-in-picture"
          referrerPolicy="no-referrer"
          title={title ?? (pageTitle || "Surface")}
          aria-hidden={hidden || undefined}
          tabIndex={hidden ? -1 : undefined}
          style={{
            display: "block",
            width: "100%",
            height: frameHeight,
            border: 0,
            visibility: hidden ? "hidden" : undefined,
            pointerEvents: hidden ? "none" : undefined,
          }}
        />
      ) : (
        fallback
      )}
    </div>
  );
}
