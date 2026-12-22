import { call, Channel as MyGoChannel, isMyGo, on } from "mygo-runtime";

declare global {
  interface Window {
    KaramasController?: { postMessage: (message: string) => void };
  }
}

type Args = Record<string, unknown>;
type ControllerCall = { token: string; id: string } & (
  | { type: "invoke"; command: string; args?: Args }
  | { type: "listen"; event: string; callback: string }
  | { type: "unlisten"; subscription: string }
);
type Request = ControllerCall extends infer T
  ? T extends ControllerCall
    ? Omit<T, "id" | "token">
    : never
  : never;
type Reply =
  | { id: string; value?: unknown; error?: unknown }
  | { callback: string; value: unknown };

// 运行时返回的 Channel 不能用 instanceof 识别，创建时登记。
const nativeChannels = new WeakSet<object>();

function nativeChannel<T>(onmessage: (value: T) => void): MyGoChannel<T> {
  const channel = new MyGoChannel<T>(onmessage);
  nativeChannels.add(channel);
  return channel;
}

function isNativeChannel(value: unknown): boolean {
  return (
    typeof value === "object" && value !== null && nativeChannels.has(value)
  );
}

// 命令 start_casting 对应 Go 的 App.StartCasting。参数合成一个对象，Channel 单独排在后面。
function native<T>(command: string, args: Args = {}): Promise<T> {
  const method = command.replace(/(?:^|_)([a-z])/g, (_, letter: string) =>
    letter.toUpperCase(),
  );
  const entries = Object.entries(args);
  const channels = entries
    .map(([, value]) => value)
    .filter((value) => isNativeChannel(value));
  const values = Object.fromEntries(
    entries.filter(([, value]) => !isNativeChannel(value)),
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

// Android 控制文档没有注入 MyGO 运行时，通过仍存活的播放文档调用外壳命令。
const pending = new Map<
  string,
  { resolve: (value: unknown) => void; reject: (error: unknown) => void }
>();
const callbacks = new Map<string, (value: unknown) => void>();

function request<T>(message: Request): Promise<T> {
  return new Promise((resolve, reject) => {
    const id = crypto.randomUUID();
    pending.set(id, { resolve: (value) => resolve(value as T), reject });
    try {
      window.KaramasController!.postMessage(JSON.stringify({ ...message, id }));
    } catch (error) {
      pending.delete(id);
      reject(error);
    }
  });
}

window.addEventListener("android-controller-message", (event) => {
  const reply = (event as CustomEvent<Reply>).detail;
  if ("callback" in reply) {
    callbacks.get(reply.callback)?.(reply.value);
    return;
  }
  const task = pending.get(reply.id);
  if (!task) return;
  pending.delete(reply.id);
  if (reply.error) task.reject(reply.error);
  else task.resolve(reply.value);
});

// 以下在播放文档中代控制文档执行命令；它的 Channel 和监听器随控制文档退出统一释放。
const subscriptions = new Map<string, () => void>();
const relays = new Set<MyGoChannel>();

function reply(token: string, message: Reply) {
  return native("send_android_controller_message", { token, message });
}

function relayArgs(args: Args = {}, token: string): Args {
  return Object.fromEntries(
    Object.entries(args).map(([key, value]) => {
      if (!value || typeof value !== "object" || !("androidChannel" in value))
        return [key, value];
      const callback = String(value.androidChannel);
      const channel = nativeChannel((payload) => {
        void reply(token, { callback, value: payload });
      });
      relays.add(channel);
      return [key, channel];
    }),
  );
}

async function relay(message: ControllerCall): Promise<unknown> {
  switch (message.type) {
    case "invoke":
      return native(message.command, relayArgs(message.args, message.token));
    case "listen":
      subscriptions.set(
        message.id,
        on(message.event, (payload) => {
          void reply(message.token, {
            callback: message.callback,
            value: { payload },
          });
        }),
      );
      return message.id;
    case "unlisten":
      subscriptions.get(message.subscription)?.();
      subscriptions.delete(message.subscription);
  }
}

if (isMyGo()) {
  on<ControllerCall>("android-controller-call", (message) => {
    void relay(message).then(
      (value) => reply(message.token, { id: message.id, value }),
      (error: unknown) => reply(message.token, { id: message.id, error }),
    );
  });
  on("android-controller-reset", () => {
    for (const dispose of subscriptions.values()) dispose();
    subscriptions.clear();
    for (const channel of relays) channel.onmessage = () => {};
    relays.clear();
  });
}

/** 是否运行在应用内。名称与 main 分支保持一致，方便同步前端。 */
export function isTauri() {
  return Boolean(window.KaramasController) || isMyGo();
}

export function invoke<T>(command: string, args?: Args): Promise<T> {
  const values = Object.fromEntries(
    Object.entries(args ?? {}).map(([key, value]) => [
      key,
      value instanceof Channel ? value.native : value,
    ]),
  );
  return window.KaramasController
    ? request({ type: "invoke", command, args: values })
    : native(command, values);
}

export class Channel<T> {
  readonly native: MyGoChannel<T> | { androidChannel: string };
  private callback = crypto.randomUUID();
  private handler: (value: T) => void = () => {};
  constructor() {
    if (window.KaramasController) {
      callbacks.set(this.callback, (value) => this.handler(value as T));
      this.native = { androidChannel: this.callback };
    } else this.native = nativeChannel<T>((value) => this.handler(value));
  }
  set onmessage(handler: (value: T) => void) {
    this.handler = handler;
  }
  dispose() {
    this.handler = () => {};
    callbacks.delete(this.callback);
  }
}

export async function listen<T>(
  event: string,
  callback: (event: { payload: T }) => void,
): Promise<() => void> {
  if (!window.KaramasController)
    return on<T>(event, (payload) => callback({ payload }));
  const id = crypto.randomUUID();
  callbacks.set(id, (value) => callback(value as { payload: T }));
  const subscription = await request<string>({
    type: "listen",
    event,
    callback: id,
  });
  return () => {
    callbacks.delete(id);
    void request({ type: "unlisten", subscription });
  };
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
