import { describe, expect, it } from "vitest";
import { buildState, makeT } from "@loomcycle/i18n";
import { fileStoredLine, volumeDownloadPath } from "./fileStored";
import { formatLine } from "../components/TerminalTranscript";
import { NAMESPACE } from "../i18n/en";
import { runs } from "../i18n/en/runs";
import uk from "../i18n/locales/uk";
import ru from "../i18n/locales/ru";
import type { RunsT } from "../i18n/runs";

const kept = {
  ref: "volume:docs:board/minutes.pdf",
  volume: "docs",
  path: "board/minutes.pdf",
  media_type: "application/pdf",
  size: 48211,
  sha256: "9c1e",
  origin: "",
  run_id: "run-1",
  from: "volume:inbox:rendered/minutes.pdf",
  op: "keep",
  download_path: "/v1/volumes/docs/files/board/minutes.pdf",
};

// A folder copy's summary event: the destination folder, no hash or type.
const summary = {
  ref: "volume:docs:board",
  volume: "docs",
  path: "board",
  op: "copy",
  from: "volume:inbox:papers",
  more_files: 3,
} as unknown as typeof kept;

function tIn(locale: "uk" | "ru"): RunsT {
  const catalogs = [locale === "uk" ? uk : ru];
  return makeT(buildState({ locale, catalogs }), NAMESPACE, runs);
}

describe("file_stored", () => {
  it("names the volume, path, type, size and how the file got there", () => {
    expect(fileStoredLine(kept)).toBe(
      "⇧ saved to volume docs: board/minutes.pdf · application/pdf · 47.1 KiB · kept from volume:inbox:rendered/minutes.pdf",
    );
    expect(fileStoredLine({ ...kept, op: "copy" })).toContain("copied from volume:inbox:rendered/minutes.pdf");
    const { from: _from, ...rendered } = kept;
    expect(fileStoredLine({ ...rendered, op: "render" })).toMatch(/· rendered from a document$/);
  });

  it("reads a folder copy's summary as one line with the plural count", () => {
    expect(fileStoredLine(summary)).toBe("…and 3 more files copied to board in volume docs");
    expect(fileStoredLine({ ...summary, more_files: 1 })).toBe("…and 1 more file copied to board in volume docs");
  });

  it("uses the Ukrainian and Russian plural forms for the summary", () => {
    const uk = tIn("uk");
    expect(fileStoredLine({ ...summary, more_files: 1 }, uk)).toBe("…і ще 1 файл скопійовано до папки board у томі docs");
    expect(fileStoredLine({ ...summary, more_files: 3 }, uk)).toBe("…і ще 3 файли скопійовано до папки board у томі docs");
    expect(fileStoredLine({ ...summary, more_files: 12 }, uk)).toBe("…і ще 12 файлів скопійовано до папки board у томі docs");
    const ru = tIn("ru");
    expect(fileStoredLine({ ...summary, more_files: 21 }, ru)).toBe("…и еще 21 файл скопирован в папку board тома docs");
    expect(fileStoredLine({ ...summary, more_files: 2 }, ru)).toBe("…и еще 2 файла скопировано в папку board тома docs");
    expect(fileStoredLine({ ...summary, more_files: 5 }, ru)).toBe("…и еще 5 файлов скопировано в папку board тома docs");
  });

  it("says the file was saved to the volume in Ukrainian and Russian", () => {
    expect(fileStoredLine(kept, tIn("uk"))).toContain("збережено у томі docs: board/minutes.pdf");
    expect(fileStoredLine(kept, tIn("ru"))).toContain("сохранено в томе docs: board/minutes.pdf");
  });

  it("offers a download in the terminal only when the event has a download path", () => {
    const row = (file: typeof kept) => ({
      seq: 4, run_id: "run-1", ts_ns: 0, type: "file_stored",
      event: { type: "file_stored", file },
    });
    const withLink = formatLine(row(kept));
    expect(withLink.payload).toBe(fileStoredLine(kept));
    expect(withLink.full).toContain("sha256: 9c1e");
    expect(withLink.volumeDownload).toBe("/v1/volumes/docs/files/board/minutes.pdf");
    expect(withLink.download).toBeUndefined();

    const { download_path: _dl, ...staticVolume } = kept;
    expect(formatLine(row(staticVolume as typeof kept)).volumeDownload).toBeUndefined();
    expect(formatLine(row(summary)).volumeDownload).toBeUndefined();
  });

  it("follows only the volume files route", () => {
    expect(volumeDownloadPath(kept)).toBe(kept.download_path);
    expect(volumeDownloadPath({ ...kept, download_path: "/v1/runs/x/inbox/a" })).toBe("");
    expect(volumeDownloadPath({ ...kept, download_path: "/v1/volumes/../_tokens" })).toBe("");
    expect(volumeDownloadPath({ ...kept, download_path: "/v1/volumes/docs/files/v1..v2.pdf" })).toBe(
      "/v1/volumes/docs/files/v1..v2.pdf",
    );
    expect(volumeDownloadPath(undefined)).toBe("");
  });
});
