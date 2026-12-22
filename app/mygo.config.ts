import { readFileSync } from "node:fs";
import { defineConfig } from "mygo-cli";
import { androidVersionCode } from "./scripts/android-version-code.ts";

const { version } = JSON.parse(
  readFileSync(new URL("./package.json", import.meta.url), "utf8"),
) as { version: string };
// 以下变量由发布流程提供。没有更新公钥的构建不带桌面应用更新；没有签名配置时，
// macOS 使用 ad-hoc 签名，Android 使用调试密钥。
const {
  KARAMAS_UPDATE_PUBLIC_KEY: publicKey,
  KARAMAS_MACOS_SIGNING_IDENTITY: signingIdentity,
  KARAMAS_NOTARY_KEYCHAIN: keychain,
  KARAMAS_ANDROID_KEYSTORE: keystore,
  KARAMAS_ANDROID_KEY_ALIAS: keyAlias,
} = process.env;

export default defineConfig({
  name: "KARAM@S",
  slug: "karamas",
  identifier: "zju.idol.karamas",
  version,
  icon: "src-mygo/icons/icon.png",
  main: "./src-mygo",
  devUrl: "http://localhost:1420",
  devCommand: "pnpm dev",
  buildCommand: "pnpm build",
  frontendDist: "dist",
  // 前端通过 services/platform.ts 按名称调用命令，生成的客户端只用于核对接口。
  bindings: ".mygo/bindings.ts",
  out: "build",
  updates: publicKey
    ? {
        publicKey,
        github: "KARAOKE-MASTER-ZJU/karamas",
        changelog: "../CHANGELOG.md",
      }
    : undefined,
  macos: {
    signingIdentity,
    notarize: keychain ? { keychainProfile: "notary", keychain } : undefined,
    infoPlist: {
      NSLocalNetworkUsageDescription: "用于发现和连接同一网络中的投屏设备。",
    },
  },
  linux: { formats: ["deb"] },
  android: {
    // 本机播放器通过回环地址读取媒体服务。
    cleartextLocalhost: true,
    versionCode: androidVersionCode(version),
    // 压缩 APK 中的原生库，减小下载体积。
    extractNativeLibs: true,
    adaptiveIcon: {
      foreground: "src-mygo/android/icons/foreground.png",
      background: "#FFEBFF",
    },
    tvBanner: "src-mygo/android/icons/tv-banner.png",
    // 沿用 Tauri 版的启动入口名，升级后桌面图标和快捷方式不会丢失。
    launcherAlias: "zju.idol.karamas.MainActivity",
    keystore,
    keyAlias,
  },
});
