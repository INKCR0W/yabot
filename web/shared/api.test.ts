import { afterEach, expect, it, vi } from "vitest";
import { request } from "./api";

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

const route = "/api/v1/chats/-100/settings/guard";

it.each(["headers", "body"])("aborts after 20 seconds while waiting for response %s", async (phase) => {
  vi.useFakeTimers();
  const aborted = vi.fn();
  vi.stubGlobal("fetch", async (_: string, { signal }: RequestInit) => {
    const pending = new Promise<never>((_, reject) => {
      signal?.addEventListener("abort", () => {
        aborted();
        reject(new Error("aborted"));
      });
    });
    return phase === "headers" ? pending : { text: () => pending };
  });

  const caller = phase === "body" ? new AbortController() : undefined;
  const result = request("GET", route, undefined, { signal: caller?.signal });
  await vi.advanceTimersByTimeAsync(19_999);
  expect(aborted).not.toHaveBeenCalled();
  await vi.advanceTimersByTimeAsync(1);
  expect(aborted).toHaveBeenCalledOnce();
  expect(await result).toMatchObject({ ok: false, status: 0, code: "network" });
  expect(caller?.signal.aborted).not.toBe(true);
});

it("waits as long as the caller allows", async () => {
  vi.useFakeTimers();
  vi.stubGlobal("fetch", (_: string, { signal }: RequestInit) => new Promise((resolve, reject) => {
    signal?.addEventListener("abort", () => reject(new Error("aborted")));
    setTimeout(() => resolve(Response.json({ slow: true })), 30_000);
  }));
  const slow = request("POST", route, {}, { timeoutMs: 45_000 });
  const tooSlow = request("POST", route, {}, { timeoutMs: 25_000 });
  await vi.advanceTimersByTimeAsync(30_000);
  expect(await slow).toMatchObject({ ok: true, data: { slow: true } });
  expect(await tooSlow).toMatchObject({ ok: false, code: "network" });
});

it("honors cancellation before the request starts", async () => {
  vi.useFakeTimers();
  const caller = new AbortController();
  vi.stubGlobal("fetch", async (_: string, { signal }: RequestInit) => {
    if (signal?.aborted) throw new Error("aborted");
    return Response.json({});
  });
  caller.abort();
  const result = request("GET", route, undefined, { signal: caller.signal });
  expect(await result).toMatchObject({ ok: false, status: 0, code: "network" });
  expect(vi.getTimerCount()).toBe(0);
});

it("stops forwarding cancellation once the response is complete", async () => {
  vi.useFakeTimers();
  const caller = new AbortController();
  const aborted = vi.fn();
  vi.stubGlobal("fetch", async (_: string, { signal }: RequestInit) => {
    signal?.addEventListener("abort", aborted);
    return Response.json({});
  });
  expect((await request("GET", route, undefined, { signal: caller.signal })).ok).toBe(true);
  caller.abort();
  expect(aborted).not.toHaveBeenCalled();
  expect(vi.getTimerCount()).toBe(0);
});

it.each([
  { session: "absent", initData: "" },
  { session: "present", initData: "user=%7B%7D&hash=abc" },
])("sends the JSON request with the Telegram session $session", async ({ initData }) => {
  vi.stubGlobal("window", { Telegram: { WebApp: { initData, initDataUnsafe: {} } } });
  const fetchMock = vi.fn(async (_input: string, _init: RequestInit) => Response.json({ etag: "new" }));
  vi.stubGlobal("fetch", fetchMock);

  const result = await request<{ etag: string }>("PUT", route, { enabled: true }, { headers: { "If-Match": "old" } });

  expect(result).toEqual({ ok: true, status: 200, data: { etag: "new" } });
  expect(fetchMock).toHaveBeenCalledTimes(1);
  const [input, init] = fetchMock.mock.calls[0]!;
  expect(input).toBe(route);
  expect(init.method).toBe("PUT");
  expect(init.body).toBe('{"enabled":true}');
  const headers = new Headers(init.headers);
  expect(headers.get("Authorization")).toBe(initData ? `tma ${initData}` : null);
  expect(headers.get("Content-Type")).toBe("application/json");
  expect(headers.get("If-Match")).toBe("old");
});

it("sends a bodyless request without a Telegram session in the selected language", async () => {
  vi.stubGlobal("navigator", { language: "zh-SG" });
  const fetchMock = vi.fn(async (_input: string, _init: RequestInit) => Response.json({ chats: [] }));
  vi.stubGlobal("fetch", fetchMock);

  await request("GET", "/api/v1/me/chats");

  const [, init] = fetchMock.mock.calls[0]!;
  const headers = new Headers(init.headers);
  expect(init.body).toBeUndefined();
  expect(headers.get("Content-Type")).toBeNull();
  expect(headers.get("Authorization")).toBeNull();
  expect(headers.get("Accept-Language")).toBe("zh");
});

const fields = { enabled: { code: "invalid_value", message: "请选择有效值。" } };
it.each([
  { status: 401, error: { code: "unauthorized", message: "Open the app again." }, fields: undefined },
  { status: 422, error: { code: "invalid", message: "设置值无效。" }, fields },
])("preserves the backend error for HTTP $status", async ({ status, error, fields }) => {
  vi.stubGlobal("fetch", vi.fn(async () => Response.json({ error, fields }, { status })));

  expect(await request("PUT", route)).toEqual({ ok: false, status, ...error, fields });
});

it.each([
  { status: 502, body: "<html>Gateway error</html>" },
  { status: 503, body: '{"error":{}}' },
  { status: 400, body: '{"error":{"code":"bad_request","message":42}}' },
  { status: 200, body: "" },
])("returns a local error for an unexpected response with HTTP $status", async ({ status, body }) => {
  vi.stubGlobal("navigator", { language: "en-US" });
  vi.stubGlobal("fetch", vi.fn(async () => new Response(body, { status })));

  expect(await request("GET", route)).toEqual({
    ok: false,
    status,
    code: "unexpected_response",
    message: "The server returned an unexpected response. Try again.",
  });
});

it.each([
  { tgCode: "", browserCode: "en-US", message: "Could not connect. Check your connection and try again." },
  { tgCode: "zh-Hans", browserCode: "en-US", message: "无法连接，请检查网络后重试。" },
])("localizes the network error for Telegram language '$tgCode'", async ({ tgCode, browserCode, message }) => {
  vi.stubGlobal("navigator", { language: browserCode });
  vi.stubGlobal("window", { Telegram: { WebApp: { initData: "signed", initDataUnsafe: { user: { language_code: tgCode } } } } });
  vi.stubGlobal("fetch", vi.fn(async () => { throw new TypeError("fetch failed"); }));

  expect(await request("GET", route)).toEqual({ ok: false, status: 0, code: "network", message });
});
