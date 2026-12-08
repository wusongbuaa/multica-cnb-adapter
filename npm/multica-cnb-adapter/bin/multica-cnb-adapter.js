#!/usr/bin/env node
// Launcher for the multica-cnb-adapter Go binary. npm installs exactly one
// platform package (an optional dependency whose os/cpu match this machine);
// this script finds its binary and runs it with the same arguments.
"use strict";

const { spawn } = require("node:child_process");
const path = require("node:path");

const PLATFORMS = {
  "darwin-arm64": "multica-cnb-adapter-darwin-arm64",
  "darwin-x64": "multica-cnb-adapter-darwin-x64",
  "linux-arm64": "multica-cnb-adapter-linux-arm64",
  "linux-x64": "multica-cnb-adapter-linux-x64",
};

function binaryPath() {
  if (process.env.MULTICA_CNB_ADAPTER_BINARY) {
    return process.env.MULTICA_CNB_ADAPTER_BINARY;
  }
  const key = `${process.platform}-${process.arch}`;
  const pkg = PLATFORMS[key];
  if (!pkg) {
    fail(`multica-cnb-adapter has no prebuilt binary for ${key}. Supported: ${Object.keys(PLATFORMS).join(", ")}.`);
  }
  try {
    return path.join(path.dirname(require.resolve(`${pkg}/package.json`)), "bin", "multica-cnb-adapter");
  } catch {
    fail(
      `The platform package ${pkg} is not installed. It is an optional dependency of ` +
        `multica-cnb-adapter; reinstall without --omit=optional / --no-optional.`,
    );
  }
}

function fail(message) {
  process.stderr.write(`${message}\n`);
  process.exit(1);
}

const child = spawn(binaryPath(), process.argv.slice(2), { stdio: "inherit" });

// Pass termination signals through so `serve` can shut down gracefully when
// a supervisor stops the node process rather than the whole process group.
for (const signal of ["SIGINT", "SIGTERM", "SIGHUP"]) {
  process.on(signal, () => child.kill(signal));
}

child.on("error", (err) => fail(`failed to start multica-cnb-adapter: ${err.message}`));
child.on("exit", (code, signal) => {
  if (signal) {
    process.removeAllListeners(signal);
    process.kill(process.pid, signal);
    return;
  }
  process.exit(code ?? 1);
});
