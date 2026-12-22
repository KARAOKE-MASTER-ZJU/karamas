import { createHash } from "node:crypto";
import {
  createReadStream,
  readFileSync,
  statSync,
  writeFileSync,
} from "node:fs";
import { basename, join } from "node:path";
import process from "node:process";
import { androidVersionCode } from "./android-version-code.ts";

const { URL } = globalThis;
const [directory, notesPath, version, repository] = process.argv.slice(2);
if (!repository)
  throw new Error(
    "用法：update-manifests.mjs <发布包目录> <更新日志> <版本> <owner>/<repo>",
  );

// 桌面清单由 mygo build 生成并签名，这里只确认各平台齐全且对应当前版本。
for (const system of ["darwin", "windows", "linux"]) {
  for (const arch of ["amd64", "arm64"]) {
    const name = `update-${system}-${arch}.json`;
    const manifest = JSON.parse(readFileSync(join(directory, name), "utf8"));
    const archive = join(directory, basename(new URL(manifest.url).pathname));
    if (
      manifest.version !== version ||
      statSync(archive).size !== manifest.size
    )
      throw new Error(`${name} 与发布包不一致`);
  }
}

const platforms = {};
for (const abi of ["arm64-v8a", "armeabi-v7a", "x86_64"]) {
  const name = `karamas-${version}-android-${abi}.apk`;
  const path = join(directory, name);
  const hash = createHash("sha256");
  for await (const chunk of createReadStream(path)) hash.update(chunk);
  platforms[abi] = {
    url: `https://github.com/${repository}/releases/download/v${version}/${name}`,
    size: statSync(path).size,
    sha256: hash.digest("hex"),
  };
}
const manifest = {
  version,
  versionCode: androidVersionCode(version),
  notes: readFileSync(notesPath, "utf8").trim(),
  platforms,
};
writeFileSync(
  join(directory, "android-update.json"),
  `${JSON.stringify(manifest, null, 2)}\n`,
);
