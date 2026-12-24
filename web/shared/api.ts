import { language } from "./lang";
import { tg } from "./tg";

const defaultTimeoutMs = 20_000;

export type RequestOptions = { headers?: HeadersInit; signal?: AbortSignal; timeoutMs?: number };

export type FieldError = { code: string; message: string };

export type APIResult<T> =
  | { ok: true; status: number; data: T }
  | ({ ok: false; status: number; fields?: Record<string, FieldError> } & FieldError);

const messages = {
  en: {
    network: "Could not connect. Check your connection and try again.",
    unexpected_response: "The server returned an unexpected response. Try again.",
  },
  zh: {
    network: "无法连接，请检查网络后重试。",
    unexpected_response: "服务器返回了异常响应，请重试。",
  },
};

function localError(status: number, code: keyof typeof messages.en): APIResult<never> {
  return { ok: false, status, code, message: messages[language()][code] };
}

export async function request<T = unknown>(
  method: string,
  path: string,
  body?: unknown,
  { headers, signal, timeoutMs = defaultTimeoutMs }: RequestOptions = {},
): Promise<APIResult<T>> {
  const requestHeaders = new Headers(headers);
  requestHeaders.set("Accept", "application/json");
  const initData = tg.initData();
  if (initData) {
    requestHeaders.set("Authorization", `tma ${initData}`);
  }
  if (!requestHeaders.has("Accept-Language")) {
    requestHeaders.set("Accept-Language", language());
  }
  const json = JSON.stringify(body);
  if (json !== undefined) {
    requestHeaders.set("Content-Type", "application/json");
  }

  if (signal?.aborted) {
    return localError(0, "network");
  }
  const controller = new AbortController();
  const abort = () => controller.abort();
  signal?.addEventListener("abort", abort);
  const timer = setTimeout(abort, timeoutMs);
  let response: Response;
  let text: string;
  try {
    response = await fetch(path, { method, headers: requestHeaders, body: json, mode: "same-origin", signal: controller.signal });
    text = await response.text();
  } catch {
    return localError(0, "network");
  } finally {
    clearTimeout(timer);
    signal?.removeEventListener("abort", abort);
  }

  const status = response.status;
  let data: unknown;
  try {
    data = JSON.parse(text);
  } catch {
    return localError(status, "unexpected_response");
  }
  if (response.ok) {
    return { ok: true, status, data: data as T };
  }

  const envelope = data as { error?: Partial<FieldError>; fields?: Record<string, FieldError> } | null;
  if (typeof envelope?.error?.code !== "string" || typeof envelope.error.message !== "string") {
    return localError(status, "unexpected_response");
  }
  return {
    ok: false,
    status,
    code: envelope.error.code,
    message: envelope.error.message,
    fields: envelope.fields,
  };
}
