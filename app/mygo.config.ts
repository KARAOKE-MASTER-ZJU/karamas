import { readFileSync } from "node:fs";
import { defineConfig } from "mygo-cli";

const { version } = JSON.parse(
  readFileSync(new URL("./package.json", import.meta.url), "utf8"),
) as { version: string };
const [major, minor, patch] = version.split("-")[0].split(".").map(Number);
// 公钥由发布流程提供；没有公钥的构建不带应用更新。
const publicKey = process.env.KARAMAS_UPDATE_PUBLIC_KEY;

export default defineConfig({
  name: "KARAM@S",
  slug: "karamas",
  identifier: "zju.idol.karamas",
  version,
  icon: "src-tauri/icons/icon.png",
  main: "./src-mygo",
  devUrl: "http://localhost:1420",
  devCommand: "pnpm dev",
  buildCommand: "pnpm build",
  frontendDist: "dist",
  // 前端通过 services/platform.ts 按名称调用命令，生成的客户端只用于核对接口。
  bindings: ".mygo/bindings.ts",
  out: "build",
  updates: publicKey
    ? { publicKey, github: "KARAOKE-MASTER-ZJU/karamas" }
    : undefined,
  macos: {
    infoPlist: {
      NSLocalNetworkUsageDescription: "用于发现和连接同一网络中的投屏设备。",
    },
  },
  android: {
    // 本机播放器通过回环地址读取媒体服务。
    cleartextLocalhost: true,
    // 与 Tauri 版的算法一致。MyGO 默认算出的数字更小，无法覆盖安装已发布的版本。
    versionCode: major * 1_000_000 + minor * 1_000 + patch,
    adaptiveIcon: {
      foreground: "src-mygo/android/icons/foreground.png",
      background: "#FFEBFF",
    },
    tvBanner: "src-mygo/android/icons/tv-banner.png",
    // 沿用 Tauri 版的启动入口名，升级后桌面图标和快捷方式不会丢失。
    launcherAlias: "zju.idol.karamas.MainActivity",
    keystore: process.env.KARAMAS_ANDROID_KEYSTORE,
    keyAlias: process.env.KARAMAS_ANDROID_KEY_ALIAS,
  },
});
