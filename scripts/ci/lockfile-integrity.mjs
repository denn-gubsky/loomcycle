// Fails when a tracked package-lock.json holds a package without an integrity
// hash.
//
// `npm ci` checks a download against that hash, and says nothing when there is
// none: the package is installed unchecked. npm itself can write such entries
// (five of them sat in packages/memory-view's lockfile), with no `resolved`
// either, so the rule is on the entry and not on its URL.
//
//   node scripts/ci/lockfile-integrity.mjs [lockfile...]   (default: every tracked one)
import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";

// What npm never hashes: a link, a workspace member (its key is a directory of
// the repository, as is the root's, ""), a package shipped inside another
// one's tarball, and a file: or git dependency.
const exempt = (key, entry) =>
  !/(^|\/)node_modules\//.test(key) ||
  entry.link === true ||
  entry.inBundle === true ||
  /^(file:|git[+:])/.test(entry.resolved ?? "");

/** The entries of a parsed lockfile that npm cannot verify, as "key@version". */
export function unverified(lock) {
  // Version 1 has no `packages`; reading it as empty would pass it unchecked.
  if (!lock.packages) throw new Error("lockfileVersion 2 or later is required");
  return Object.entries(lock.packages)
    .filter(([key, entry]) => !exempt(key, entry) && !entry.integrity)
    .map(([key, entry]) => `${key}@${entry.version}`);
}

function main(args) {
  const files = args.length
    ? args
    : execFileSync("git", ["ls-files", "-z", "--", ":(top,glob)**/package-lock.json"], { encoding: "utf8" })
        .split("\0")
        .filter(Boolean);
  if (files.length === 0) throw new Error("no package-lock.json found");
  let bad = 0;
  for (const file of files) {
    for (const entry of unverified(JSON.parse(readFileSync(file, "utf8")))) {
      console.error(`${file}: ${entry} has no integrity hash`);
      bad++;
    }
  }
  if (bad > 0) {
    console.error("\nnpm ci cannot verify these packages. Add `resolved` and `integrity` from `npm view <name>@<version> dist`.");
    process.exit(1);
  }
  console.log(`every package in ${files.length} lockfiles has an integrity hash`);
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) main(process.argv.slice(2));
