"use strict";

const crypto = require("node:crypto");
const fs = require("node:fs");
const path = require("node:path");

const root = path.resolve(__dirname, "..");

function filesUnder(relativeRoot, projectRoot = root) {
  const absoluteRoot = path.join(projectRoot, relativeRoot);
  const result = [];
  const visit = (directory) => {
    for (const entry of fs.readdirSync(directory, { withFileTypes: true }).sort((a, b) => a.name.localeCompare(b.name))) {
      const absolute = path.join(directory, entry.name);
      if (entry.isDirectory()) visit(absolute);
      else result.push(absolute);
    }
  };
  visit(absoluteRoot);
  return result;
}

function sourceFingerprint(projectRoot = root) {
  const hash = crypto.createHash("sha256");
  const desktopConfig = JSON.parse(fs.readFileSync(path.join(projectRoot, "desktop", "package.json"), "utf8"));
  const desktopRuntimeFiles = desktopConfig.build.files
    .filter((name) => name.endsWith(".cjs") && name !== "backend-digest.cjs")
    .sort()
    .map((name) => path.join(projectRoot, "desktop", name));
  // Include build inputs, not test fixtures or generated binaries (the latter
  // contain this fingerprint and would create a circular dependency).
  const buildInputs = [
    "go.mod", "go.sum", "backend/prestige_chromas.json", "backend/announcements/announcements.json", "desktop/package.json", "desktop/package-lock.json",
    "build-desktop.sh", "build-desktop-windows.ps1", "build-windows.ps1", "scripts/build-stage.cjs", "scripts/normalize-source-line-endings.cjs", "scripts/go-test-shards.cjs",
    "desktop/build-resize-border.cjs", "desktop/native/resize-border/binding.gyp", "desktop/native/resize-border/resize_border.cc",
    "desktop/source-fingerprint.cjs", "desktop/apply-portable-template.cjs", "desktop/apply-update-timing-template.cjs",
    "desktop/verify-embedded-riot-key.cjs", "desktop/verify-build-fingerprint.cjs", "desktop/release-build.cjs",
    "desktop/verify-packaged-runtime.cjs", "desktop/nsis/portable.nsi", "desktop/nsis/installer.nsh",
    "desktop/generate-backend-digest.cjs",
    "desktop/verify-license-release.cjs", "desktop/verify-license-staging-pack.cjs", "scripts/build-license-staging.cjs",
    "desktop/assets/hexcore-icon.ico", "installer/ui/app.ico", "backend/data/reroll_pool_14_5.txt", "backend/data/reroll_pool_14_5.json",
    "backend/data/skin_release_dates.json", "backend/data/skin_release_overrides.json",
    "backend/data/augment_descriptions_20261017.json", "backend/data/augment_catalog_20260924.json", "backend/data/augment_icons_20260924.bin",
    "backend/data/arena_items_20260924.json", "backend/data/champion_names_16.19.1_zh_cn.json",
    "backend/data/champion_icons_16.19.1.bin",
  ].map((name) => path.join(projectRoot, name));
  const files = [...new Set([
    ...filesUnder("backend/web", projectRoot).filter((name) => !name.endsWith(".cjs")),
    ...filesUnder("backend", projectRoot).filter((name) => name.endsWith(".go") && !name.endsWith("_test.go")),
    ...(fs.existsSync(path.join(projectRoot, "spellinput"))
      ? filesUnder("spellinput", projectRoot).filter((name) => name.endsWith(".go") && !name.endsWith("_test.go"))
      : []),
    ...desktopRuntimeFiles,
    ...filesUnder("installer", projectRoot).filter((file) => {
      const relative = path.relative(path.join(projectRoot, "installer"), file).replaceAll(path.sep, "/");
      return !relative.startsWith("payload/files/") && !relative.startsWith("_shots/") &&
        !relative.endsWith("_test.go") && !relative.endsWith(".test.cjs") &&
        /\.(go|mod|sum|html|png|manifest|syso|cjs|js)$/.test(relative);
    }),
    ...buildInputs,
  ])].sort();
  for (const file of files) {
    hash.update(path.relative(projectRoot, file).replaceAll(path.sep, "/"));
    hash.update("\0");
    hash.update(fs.readFileSync(file));
    hash.update("\0");
  }
  return hash.digest("hex").slice(0, 12);
}

module.exports = { sourceFingerprint };
if (require.main === module) process.stdout.write(`${sourceFingerprint()}\n`);
