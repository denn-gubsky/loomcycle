"use client";
// Each package's whole entry, so the host bundler resolves every module and
// every import the package ships — on the client and in the server render.
import * as CodeEditor from "@loomcycle/code-editor";
import * as DefFields from "@loomcycle/def-fields";
import * as Explorer from "@loomcycle/explorer";
import * as FluidHost from "@loomcycle/fluid-host";
import * as Library from "@loomcycle/library";
import * as Loomboard from "@loomcycle/loomboard";
import * as MemoryView from "@loomcycle/memory-view";
import * as Universe from "@loomcycle/universe";

const packages = { CodeEditor, DefFields, Explorer, FluidHost, Library, Loomboard, MemoryView, Universe };

export default function Page() {
  return (
    <ul>
      {Object.entries(packages).map(([name, mod]) => (
        <li key={name}>
          {name}: {Object.keys(mod).length} exports
        </li>
      ))}
    </ul>
  );
}
