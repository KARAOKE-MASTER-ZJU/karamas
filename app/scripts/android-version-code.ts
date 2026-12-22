/** 与 Tauri 版的算法一致。MyGO 默认算出的数字更小，无法覆盖安装已发布的版本。 */
export function androidVersionCode(version: string): number {
  const [major = 0, minor = 0, patch = 0] = version
    .replace(/[-+].*/, "")
    .split(".")
    .map(Number);
  return major * 1_000_000 + minor * 1_000 + patch;
}
