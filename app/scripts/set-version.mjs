import process from "node:process";
import { log, error } from "node:console";
import { readFileSync, writeFileSync } from "node:fs";
import { fileURLToPath, URL } from "node:url";

const [version, ...extra] = process.argv.slice(2);
const number = "(?:0|[1-9][0-9]*)";
const prerelease = `(?:${number}|[0-9]*[A-Za-z-][0-9A-Za-z-]*)`;
const semver = new RegExp(
  `^${number}\\.${number}\\.${number}(?:-${prerelease}(?:\\.${prerelease})*)?(?:\\+[0-9A-Za-z-]+(?:\\.[0-9A-Za-z-]+)*)?$`,
);

// 把 [Unreleased] 下的记录归入新版本；已有该版本标题时保持原样。
function addChangelogHeading(source) {
  const escaped = version.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  if (new RegExp(`^## \\[${escaped}\\](?: - .+)?$`, "m").test(source)) {
    return source;
  }
  const headings = [
    ...source.matchAll(/^## \[Unreleased\][^\S\r\n]*(\r?\n)/gm),
  ];
  if (headings.length !== 1) {
    throw new Error("CHANGELOG.md 中未找到唯一的 [Unreleased] 标题");
  }
  const [{ 0: heading, 1: newline, index }] = headings;
  const start = index + heading.length;
  const rest = source.slice(start);
  const next = rest.search(/^## /m);
  if (!(next === -1 ? rest : rest.slice(0, next)).trim()) {
    throw new Error("CHANGELOG.md 的 [Unreleased] 下还没有更新记录");
  }
  return `${source.slice(0, start)}${newline}## [${version}]${newline}${rest}`;
}

try {
  if (!version || extra.length || !semver.test(version)) {
    throw new Error(
      "用法：pnpm version:set <版本号>，例如 0.2.0 或 0.2.0-beta.1",
    );
  }

  const paths = ["app/package.json", "CHANGELOG.md"];
  const files = paths.map((path) => {
    const absolute = fileURLToPath(new URL(`../../${path}`, import.meta.url));
    return { path, absolute, original: readFileSync(absolute, "utf8") };
  });
  const app = JSON.parse(files[0].original);
  app.version = version;
  const updated = [
    `${JSON.stringify(app, null, 2)}\n`,
    addChangelogHeading(files[1].original),
  ];

  const written = [];
  try {
    for (const [index, file] of files.entries()) {
      written.push(file);
      writeFileSync(file.absolute, updated[index]);
    }
  } catch (cause) {
    for (const file of written) writeFileSync(file.absolute, file.original);
    throw cause;
  }
  log(`应用版本已更新为 ${version}`);
  log(
    updated[1] === files[1].original
      ? `CHANGELOG.md 已有 [${version}] 记录，未改动`
      : `CHANGELOG.md 已把 [Unreleased] 下的记录归入 [${version}]`,
  );
} catch (cause) {
  error(cause.message);
  process.exitCode = 1;
}
