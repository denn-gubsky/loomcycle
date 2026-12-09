import { useState } from "react";
import { downloadInboxFile } from "../api";
import { ApiError } from "../lib/apiError";
import { useRunsT } from "../i18n/runs";

// VolumeDownloadButton saves a file a `file_stored` event names from its named
// volume (RFC HS): GET /v1/volumes/<volume>/files/<path> with the viewer's own
// session. The route, not the event, decides who may read it, so a 404 (the
// file is gone, or this viewer may not see it) reads as "not available to
// you" rather than a raw error.
export function VolumeDownloadButton({ downloadPath }: { downloadPath: string }) {
  const t = useRunsT();
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  const name = fileName(downloadPath);
  return (
    <span className="inbox-download" onClick={(e) => e.stopPropagation()}>
      <button
        type="button"
        className="ghost-btn"
        disabled={busy}
        title={t("runs.volume.download.title")}
        onClick={async () => {
          setBusy(true);
          setErr("");
          try {
            await downloadInboxFile(downloadPath, name);
          } catch (e) {
            if (e instanceof ApiError && e.status === 404) setErr(t("runs.volume.notAvailable"));
            else setErr(e instanceof Error ? e.message : String(e));
          } finally {
            setBusy(false);
          }
        }}
      >
        {busy ? t("runs.inbox.downloading") : t("runs.inbox.download")}
      </button>
      {err && <span className="err"> {err}</span>}
    </span>
  );
}

// fileName is the route's last segment unescaped: the name the browser saves.
function fileName(downloadPath: string): string {
  const last = downloadPath.split("/").pop() || "";
  try {
    return decodeURIComponent(last) || "file";
  } catch {
    return last || "file";
  }
}
