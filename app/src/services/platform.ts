import { call, Channel as MyGoChannel, isMyGo, on } from "mygo-runtime";

type Args = Record<string, unknown>;

// 命令 start_casting 对应 Go 的 App.StartCasting。参数合成一个对象，Channel 单独排在后面。
export function invoke<T>(command: string, args: Args = {}): Promise<T> {
  const method = command.replace(/(?:^|_)([a-z])/g, (_, letter: string) =>
    letter.toUpperCase(),
  );
  const entries = Object.entries(args);
  const channels = entries.flatMap(([, value]) =>
    value instanceof Channel ? [value.native] : [],
  );
  const values = Object.fromEntries(
    entries.filter(([, value]) => !(value instanceof Channel)),
  );
  return call<T>(`App.${method}`, values, ...channels).catch(
    (error: unknown) => {
      throw decodeError(error);
    },
  );
}

// Go 错误只能带一段文本，外壳把 { code, message } 编码在里面。
function decodeError(error: unknown): unknown {
  if (!(error instanceof Error)) return error;
  try {
    const decoded: unknown = JSON.parse(error.message);
    if (decoded && typeof decoded === "object" && "code" in decoded)
      return decoded;
  } catch {
    // 不是外壳返回的错误，保留原文。
  }
  return error;
}

/** 是否运行在应用内。名称与 main 分支保持一致，方便同步前端。 */
export function isTauri() {
  return isMyGo();
}

export class Channel<T> {
  readonly native: MyGoChannel<T>;
  private handler: (value: T) => void = () => {};
  constructor() {
    this.native = new MyGoChannel<T>((value) => this.handler(value));
  }
  set onmessage(handler: (value: T) => void) {
    this.handler = handler;
  }
  dispose() {
    this.handler = () => {};
  }
}

export async function listen<T>(
  event: string,
  callback: (event: { payload: T }) => void,
): Promise<() => void> {
  return on<T>(event, (payload) => callback({ payload }));
}

export function emit(event: string, payload: unknown = null): Promise<void> {
  return invoke("emit", { event, payload });
}

export async function onBackButtonPress(callback: () => void) {
  const dispose = await listen("android-back", callback);
  await invoke("intercept_back", { enabled: true });
  return {
    unregister: async () => {
      dispose();
      await invoke("intercept_back", { enabled: false });
    },
  };
}

export function getVersion(): Promise<string> {
  return invoke("get_version");
}

export function openUrl(url: string): Promise<void> {
  return invoke("open_url", { url });
}
