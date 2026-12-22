import { readFileSync } from "node:fs";
import { defineConfig } from "mygo-cli";

const { version } = JSON.parse(
  readFileSync(new URL("./package.json", import.meta.url), "utf8"),
) as { version: string };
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
});
