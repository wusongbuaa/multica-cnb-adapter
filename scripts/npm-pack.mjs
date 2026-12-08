#!/usr/bin/env node
// Turns a GoReleaser dist/ directory into npm packages under dist/npm/:
// one package per platform holding the binary, plus the main package whose
// launcher picks the right one. The main package pins every platform package
// to the same version through optionalDependencies, so npm installs only the
// one whose os/cpu match (the esbuild layout).
//
// Usage: node scripts/npm-pack.mjs [dist-dir]
import { chmodSync, copyFileSync, cpSync, mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const dist = path.resolve(process.argv[2] ?? path.join(root, "dist"));
const out = path.join(dist, "npm");

const NODE_ARCH = { amd64: "x64", arm64: "arm64" };
const NODE_OS = { linux: "linux", darwin: "darwin" };

const { version } = JSON.parse(readFileSync(path.join(dist, "metadata.json"), "utf8"));
const artifacts = JSON.parse(readFileSync(path.join(dist, "artifacts.json"), "utf8"));
const main = JSON.parse(readFileSync(path.join(root, "npm/multica-cnb-adapter/package.json"), "utf8"));

rmSync(out, { recursive: true, force: true });

const optional = {};
for (const a of artifacts.filter((a) => a.type === "Binary" && a.name === "multica-cnb-adapter")) {
  const os = NODE_OS[a.goos];
  const cpu = NODE_ARCH[a.goarch];
  if (!os || !cpu) throw new Error(`unexpected target ${a.goos}/${a.goarch}`);
  const name = `${main.name}-${os}-${cpu}`;
  const dir = path.join(out, name);
  mkdirSync(path.join(dir, "bin"), { recursive: true });
  const bin = path.join(dir, "bin", "multica-cnb-adapter");
  copyFileSync(path.resolve(root, a.path), bin);
  chmodSync(bin, 0o755);
  copyFileSync(path.join(root, "LICENSE"), path.join(dir, "LICENSE"));
  writeFileSync(
    path.join(dir, "README.md"),
    `# ${name}\n\nThe ${os}/${cpu} binary of [${main.name}](https://www.npmjs.com/package/${main.name}). Install \`${main.name}\` instead of this package.\n`,
  );
  writeJSON(path.join(dir, "package.json"), {
    name,
    version,
    description: `${main.description} (${os}/${cpu} binary)`,
    license: main.license,
    homepage: main.homepage,
    repository: main.repository,
    os: [os],
    cpu: [cpu],
    files: ["bin/"],
    preferUnplugged: true,
  });
  optional[name] = version;
}

const expected = Object.keys(NODE_OS).length * Object.keys(NODE_ARCH).length;
if (Object.keys(optional).length !== expected) {
  throw new Error(`expected ${expected} binaries in ${dist}/artifacts.json, found ${Object.keys(optional).length}`);
}

const mainDir = path.join(out, main.name);
cpSync(path.join(root, "npm/multica-cnb-adapter/bin"), path.join(mainDir, "bin"), { recursive: true });
chmodSync(path.join(mainDir, "bin/multica-cnb-adapter.js"), 0o755);
copyFileSync(path.join(root, "LICENSE"), path.join(mainDir, "LICENSE"));
copyFileSync(path.join(root, "README.md"), path.join(mainDir, "README.md"));
writeJSON(path.join(mainDir, "package.json"), {
  ...main,
  version,
  optionalDependencies: Object.fromEntries(Object.entries(optional).sort()),
});

for (const name of [...Object.keys(optional).sort(), main.name]) {
  console.log(path.join(out, name));
}

function writeJSON(file, value) {
  writeFileSync(file, `${JSON.stringify(value, null, 2)}\n`);
}
