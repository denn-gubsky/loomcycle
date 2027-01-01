// node --test scripts/ci/lockfile-integrity.test.mjs
import assert from "node:assert/strict";
import { test } from "node:test";
import { unverified } from "./lockfile-integrity.mjs";

const tarball = "https://registry.npmjs.org/a/-/a-1.0.0.tgz";

test("a package without a hash is reported, with or without its URL", () => {
  const packages = {
    "": { name: "root" },
    "node_modules/ok": { version: "1.0.0", resolved: tarball, integrity: "sha512-x" },
    "node_modules/url-only": { version: "1.0.0", resolved: tarball },
    "node_modules/bare": { version: "2.0.0", dev: true },
    "node_modules/ok/node_modules/@s/nested": { version: "3.0.0" },
  };
  assert.deepEqual(unverified({ packages }), [
    "node_modules/url-only@1.0.0",
    "node_modules/bare@2.0.0",
    "node_modules/ok/node_modules/@s/nested@3.0.0",
  ]);
});

test("what npm never hashes is not reported", () => {
  const packages = {
    "": { name: "root" },
    "packages/member": { version: "1.0.0" },
    "node_modules/member": { resolved: "packages/member", link: true },
    "node_modules/host/node_modules/bundled": { version: "1.0.0", inBundle: true },
    "node_modules/local": { version: "1.0.0", resolved: "file:../local.tgz" },
    "node_modules/from-git": { version: "1.0.0", resolved: "git+ssh://git@github.com/o/r.git#abc" },
  };
  assert.deepEqual(unverified({ packages }), []);
});

test("a lockfile without the packages map is refused, not passed", () => {
  assert.throws(() => unverified({ lockfileVersion: 1, dependencies: {} }), /lockfileVersion/);
});
