import type { FileCapturedEventInfo } from "../api";
import { englishRunsT, type RunsT } from "../i18n/runs";
import { humanBytes } from "./fileCaptured";

// fileStoredLine is the one line a `file_stored` event (RFC HS) renders as, in
// the run page's cards and the terminal alike: where the File tool put a file
// that outlives the run, its type and size, and how it got there. A folder
// copy's summary event (more_files) reads as one "…and N more files" line.
export function fileStoredLine(f: FileCapturedEventInfo | undefined, t: RunsT = englishRunsT): string {
  if (!f) return t("runs.terminal.fileKept");
  if (f.more_files !== undefined) {
    return t("runs.terminal.fileStored.more", {
      count: f.more_files,
      folder: f.path || f.ref || "?",
      volume: f.volume || "?",
    });
  }
  const where =
    f.volume && f.path ? t("runs.terminal.fileStored", { volume: f.volume, path: f.path }) : f.ref || "?";
  const parts = [where];
  if (f.media_type) parts.push(f.media_type);
  if (f.size !== undefined) parts.push(humanBytes(f.size));
  const how = storedHow(f, t);
  if (how) parts.push(how);
  return `⇧ ${parts.join(" · ")}`;
}

function storedHow(f: FileCapturedEventInfo, t: RunsT): string {
  switch (f.op) {
    case "keep":
      return f.from ? t("runs.terminal.fileStored.keep", { from: f.from }) : "";
    case "copy":
      return f.from ? t("runs.terminal.fileStored.copy", { from: f.from }) : "";
    case "render":
      return t("runs.terminal.fileStored.render");
    default:
      return f.from ? t("runs.terminal.fileFrom", { origin: f.from }) : "";
  }
}

// volumeDownloadPath is the event's download_path when it names the volume
// files route, and "" otherwise. The path comes from the server, but it is
// fetched with the viewer's session, so only that one route is followed.
export function volumeDownloadPath(f: FileCapturedEventInfo | undefined): string {
  const p = f?.download_path ?? "";
  const dotSegment = p.split(/[/?#]/).some((s) => s === "." || s === "..");
  return p.startsWith("/v1/volumes/") && !dotSegment ? p : "";
}
