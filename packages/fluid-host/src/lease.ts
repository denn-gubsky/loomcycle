// One lease per page and client connection, shared by every frame that shows
// the page.
//
// A lease on the server is not counted: it is the latest end any client asked
// for, and a DELETE ends it for all of them (docs/WORKSPACES.md, "Keeping it
// open"). So two frames of one page must not each release it, and a frame
// that unmounts and mounts again at once (React's StrictMode, a canvas that
// re-parents a node) must not let its release land after the new lease. The
// holders here are counted, and the release waits a moment for a new holder.

/** The exposure-lease methods of `@loomcycle/client`'s `LoomcycleClient`. */
export interface LeaseClient {
  leaseExposure(id: string, ttlS: number, opts?: { signal?: AbortSignal }): Promise<unknown>;
  releaseExposureLease(id: string, opts?: { signal?: AbortSignal }): Promise<void>;
}

export interface HoldOptions {
  /** The lease's length in seconds; it is renewed at half of it. */
  ttlS: number;
  /** End the lease when the last holder lets go. */
  release: boolean;
  /** A lease that could not be taken or renewed. */
  onError?: (err: unknown) => void;
}

/** How long a release waits for a new holder of the same page. */
export const RELEASE_GRACE_MS = 250;

interface Holder {
  onError?: (err: unknown) => void;
}

interface Entry {
  holders: Set<Holder>;
  ttlS: number;
  release: boolean;
  renewTimer?: ReturnType<typeof setInterval>;
  releaseTimer?: ReturnType<typeof setTimeout>;
  /** The server refused the lease for good (leases off, page closed). */
  stopped: boolean;
}

const byClient = new WeakMap<object, Map<string, Entry>>();

/** A refusal that renewing cannot cure: leases turned off (403), the page
 *  closed or not this user's (404), or the credential gone (401). */
function isFinal(err: unknown): boolean {
  const status = (err as { status?: unknown } | null)?.status;
  return status === 401 || status === 403 || status === 404;
}

/** holdLease takes (or joins) the lease on a page and keeps it renewed until
 *  the returned function is called. */
export function holdLease(client: LeaseClient, id: string, opts: HoldOptions): () => void {
  let entries = byClient.get(client);
  if (!entries) {
    entries = new Map();
    byClient.set(client, entries);
  }
  let entry = entries.get(id);
  if (!entry) {
    entry = { holders: new Set(), ttlS: opts.ttlS, release: false, stopped: false };
    entries.set(id, entry);
  }
  const e = entry;
  const holder: Holder = { onError: opts.onError };
  e.holders.add(holder);
  e.release = e.release || opts.release;
  if (e.releaseTimer !== undefined) {
    clearTimeout(e.releaseTimer);
    e.releaseTimer = undefined;
  }

  const take = () => {
    if (e.stopped) return;
    client.leaseExposure(id, e.ttlS).catch((err: unknown) => {
      if (isFinal(err)) {
        e.stopped = true;
        if (e.renewTimer !== undefined) clearInterval(e.renewTimer);
        e.renewTimer = undefined;
      }
      for (const h of e.holders) h.onError?.(err);
    });
  };

  if (e.renewTimer === undefined && !e.stopped) {
    take();
    e.renewTimer = setInterval(take, Math.max(1, e.ttlS / 2) * 1000);
  }

  let held = true;
  return () => {
    if (!held) return;
    held = false;
    e.holders.delete(holder);
    if (e.holders.size > 0) return;
    if (e.renewTimer !== undefined) clearInterval(e.renewTimer);
    e.renewTimer = undefined;
    const done = () => {
      e.releaseTimer = undefined;
      if (entries.get(id) === e) entries.delete(id);
      // A lease the server refused was never taken; there is none to end.
      if (e.release && !e.stopped) client.releaseExposureLease(id).catch(() => {});
    };
    e.releaseTimer = setTimeout(done, RELEASE_GRACE_MS);
  };
}
