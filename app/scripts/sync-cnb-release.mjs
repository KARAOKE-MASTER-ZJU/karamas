import { execFileSync } from "node:child_process";
import * as fs from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { env } from "node:process";

const { fetch, URL } = globalThis;
const { RELEASE_TAG: tag, CNB_RELEASE_TOKEN: token } = env;
if (!token) throw new Error("请配置 CNB_RELEASE_TOKEN");
const api = "https://api.cnb.cool";
const base = `/${env.CNB_RELEASE_REPO}/-/releases`;
const download = `/download/${encodeURIComponent(tag)}/`;
const github = `https://github.com/${env.GH_REPO}/releases${download}`;
const mirror = `https://cnb.cool${base}${download}`;
const gh = (...args) => execFileSync("gh", args, { encoding: "utf8" });

async function cnb(path, method = "GET", data) {
  const url = new URL(path, api);
  if (url.origin !== api) throw new Error("CNB 接口地址无效");
  const headers = {
    Authorization: `Bearer ${token}`,
    Accept: "application/json",
    ...(data !== undefined && { "Content-Type": "application/json" }),
  };
  const body = JSON.stringify(data);
  const res = await fetch(url, { method, headers, body, redirect: "error" });
  if (method === "GET" && res.status === 404) return null;
  if (!res.ok) throw new Error(`CNB 请求失败，HTTP ${res.status}`);
  return res;
}

using dir = fs.mkdtempDisposableSync(join(tmpdir(), "karamas-"));
gh("release", "download", tag, "--dir", dir.path);
const { body: notes } = JSON.parse(
  gh("release", "view", tag, "--json", "body"),
);
// 桌面端按文件名从清单所在的源下载更新包，只有 Android 清单需要改写下载地址。
const manifestPath = join(dir.path, "android-update.json");
const manifest = JSON.parse(fs.readFileSync(manifestPath, "utf8"));
for (const platform of Object.values(manifest.platforms)) {
  if (!platform.url.startsWith(github))
    throw new Error("android-update.json 下载地址与当前版本不符");
  platform.url = mirror + platform.url.slice(github.length);
}
fs.writeFileSync(manifestPath, `${JSON.stringify(manifest, null, 2)}\n`);

const prerelease = tag.includes("-");
const draft = {
  tag_name: tag,
  target_commitish: "main",
  name: tag,
  body: notes,
  prerelease,
  draft: true,
  make_latest: "false",
};
const existing = await cnb(`${base}/tags/${encodeURIComponent(tag)}`);
const release = existing ?? (await cnb(base, "POST", draft));
const { id } = await release.json();
const path = `${base}/${id}`;
for (const name of fs.readdirSync(dir.path)) {
  const body = fs.readFileSync(join(dir.path, name));
  const info = { asset_name: name, size: body.length, overwrite: true, ttl: 0 };
  const ticket = await cnb(`${path}/asset-upload-url`, "POST", info);
  const { upload_url: url, verify_url } = await ticket.json();
  if (new URL(url).protocol !== "https:")
    throw new Error("上传地址必须使用 HTTPS");
  const headers = { "Content-Type": "application/octet-stream" };
  const upload = await fetch(url, { method: "PUT", headers, body });
  if (!upload.ok) throw new Error(`上传 ${name} 失败，HTTP ${upload.status}`);
  await cnb(verify_url, "POST");
}
await cnb(path, "PATCH", { draft: false, make_latest: String(!prerelease) });
