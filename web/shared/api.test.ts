import { afterEach, expect, it, vi } from "vitest";
import { request } from "./api";

afterEach(() => vi.unstubAllGlobals());

const route = "/api/v1/chats/-100/settings/guard";

it.each([
  { session: "absent", initData: "" },
  { session: "present", initData: "user=%7B%7D&hash=abc" },
])("sends the JSON request with the Telegram session $session", async ({ initData }) => {
  vi.stubGlobal("window", { Telegram: { WebApp: { initData, initDataUnsafe: {} } } });
  const fetchMock = vi.fn(async (_input: string, _init: RequestInit) => Response.json({ etag: "new" }));
  vi.stubGlobal("fetch", fetchMock);

  const result = await request<{ etag: string }>("PUT", route, { enabled: true }, { "If-Match": "old" });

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
