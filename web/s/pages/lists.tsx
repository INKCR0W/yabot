import { useSignal } from "@preact/signals";
import { useContext, useEffect, useId } from "preact/hooks";
import type { APIResult } from "../../shared/api";
import { tg } from "../../shared/tg";
import type { ConfirmationPopup } from "../../shared/tg";
import { Cell, Section, Skeleton } from "../components";
import type { ListKind } from "../nav";
import { appendPeerPage, formatPeerRow, insertPeerEntry, parsePeerRef, peerTitle } from "../peer-list";
import type { Peer, PeerListEntry, PeerListPage } from "../peer-list";
import { call, chatPath, EntryContext, expired, saving, stack, useNavigate } from "../store";
import { settingsText } from "../text";
import { LoadError, MaintainerDenied, PageTitle } from "./common";

type ListProps = {
  path: string;
  peersPath: string;
  title: string;
  footer?: string;
  chatID?: number;
};

type PreviewPeer = Peer & { type?: "user" | "group" | "channel" };
type Preview = { kind: "ready"; peer: PreviewPeer } | { kind: "missing" } | { kind: "error"; message: string };
type Input = { raw: string; ref?: ReturnType<typeof parsePeerRef>; preview?: Preview };
type Edit = (
  | { method: "PUT"; entry: Omit<PeerListEntry, "added_at"> }
  | { method: "DELETE"; id: number }
) & { popup?: ConfirmationPopup };

const previewDelayMs = 400;
const maxPopupTitleLength = 64;

export function ListsPage({ chatID, list }: { chatID: number; list: ListKind }) {
  const text = settingsText();
  return (
    <PeerList
      path={chatPath(chatID, `/${list}`)}
      peersPath={chatPath(chatID, "/peers")}
      title={text[list]}
      footer={list === "blacklist" ? text.blacklistFooter : text.operatorsFooter}
      chatID={chatID}
    />
  );
}

export function GlobalBlacklistPage() {
  return (
    <PeerList
      path="/api/v1/maintainer/blacklist"
      peersPath="/api/v1/maintainer/peers"
      title={settingsText().globalBlacklist}
    />
  );
}

function PeerList({ path, peersPath, title, footer, chatID }: ListProps) {
  const scope = chatID === undefined ? "global" : "group";
  const text = settingsText();
  const origin = useContext(EntryContext);
  const navigate = useNavigate();
  const errorID = useId();
  const page = useSignal<PeerListPage | undefined>(undefined);
  const loading = useSignal(false);
  const loadError = useSignal<string | undefined>(undefined);
  const denied = useSignal<string | undefined>(undefined);
  const removeError = useSignal("");
  const addError = useSignal("");
  const input = useSignal<Input>({ raw: "" });
  const entered = useSignal<number | undefined>(undefined);

  function isTop() {
    return !expired.value && stack.value[stack.value.length - 1]?.id === origin;
  }

  function handleAccessError({ status, code, message }: Extract<APIResult<never>, { ok: false }>) {
    if (status === 401) {
      return true;
    }
    if (status === 403) {
      if (chatID === undefined) {
        denied.value = message;
        return true;
      }
      if (code === "forbidden") {
        navigate({ type: "claim", chatID });
        return true;
      }
    }
    return false;
  }

  async function loadEntries(after: number | null) {
    if (loading.value || saving.value || !isTop()) {
      return;
    }
    loading.value = true;
    loadError.value = undefined;
    const query = after === null ? "" : `?after=${after}`;
    const result = await call<PeerListPage>("GET", `${path}${query}`);
    loading.value = false;
    if (!isTop()) {
      return;
    }
    if (result.ok) {
      const current = page.value;
      page.value = current && after !== null ? appendPeerPage(current, result.data) : result.data;
    } else if (!handleAccessError(result)) {
      loadError.value = result.message;
    }
  }

  useEffect(() => {
    void loadEntries(null);
  }, [path]);

  async function previewInput(draft: Input, ref: NonNullable<Input["ref"]>) {
    if (input.value !== draft || !isTop()) {
      return;
    }
    const result = await call<PreviewPeer>("GET", `${peersPath}/${encodeURIComponent(ref.value)}`);
    if (input.value !== draft || !isTop()) {
      return;
    }
    let preview: Preview;
    if (result.ok) {
      preview = { kind: "ready", peer: result.data };
    } else if (handleAccessError(result)) {
      return;
    } else if (result.status === 404 && ref.kind === "id") {
      preview = { kind: "missing" };
    } else {
      preview = { kind: "error", message: result.message };
    }
    input.value = { ...draft, preview };
  }

  const draft = input.value;
  useEffect(() => {
    const { ref } = draft;
    if (ref && !draft.preview) {
      const timer = setTimeout(() => void previewInput(draft, ref), previewDelayMs);
      return () => clearTimeout(timer);
    }
  }, [draft]);

  async function editPeer(edit: Edit) {
    if (loading.value || saving.value || !isTop()) {
      return;
    }
    saving.value = true;
    try {
      if (edit.popup && !(await tg.showPopup(edit.popup))) {
        return;
      }
      if (!isTop()) {
        return;
      }
      if (edit.method === "PUT") {
        addError.value = "";
      } else {
        removeError.value = "";
      }
      const id = edit.method === "PUT" ? edit.entry.id : edit.id;
      const result = await call(edit.method, `${path}/${id}`);
      if (!isTop()) {
        return;
      }
      if (!result.ok) {
        if (!handleAccessError(result)) {
          (edit.method === "PUT" ? addError : removeError).value = result.message;
        }
        return;
      }
      const current = page.value;
      if (edit.method === "PUT" && current) {
        const updated = insertPeerEntry(current, { ...edit.entry, added_at: Math.floor(Date.now() / 1000) });
        if (updated !== current) {
          entered.value = id;
          page.value = updated;
        }
        input.value = { raw: "" };
      } else if (edit.method === "DELETE" && current) {
        page.value = { ...current, entries: current.entries.filter(entry => entry.id !== id) };
      }
    } finally {
      saving.value = false;
    }
  }

  function addPeer() {
    const { ref, preview } = input.value;
    const peer = preview?.kind === "ready" ? preview.peer : undefined;
    const id = ref?.kind === "id" ? ref.value : peer?.id;
    if (id === undefined) {
      return;
    }
    const isChat = scope === "global" && (id < 0 || peer?.type === "group" || peer?.type === "channel");
    void editPeer({
      method: "PUT",
      entry: { id, name: peer?.name ?? "", username: peer?.username ?? "", title: isChat ? peer?.name : undefined },
      popup: isChat ? {
        title: text.banChatTitle,
        message: text.banChatMessage,
        cancelText: text.cancel,
        confirmText: text.ban,
      } : undefined,
    });
  }

  function removePeer(entry: PeerListEntry) {
    const id = String(entry.id);
    const title = text.removePeerTitle(entry.title || entry.name || id);
    void editPeer({
      method: "DELETE",
      id: entry.id,
      popup: {
        title: title.length <= maxPopupTitleLength ? title : text.removePeerTitle(id),
        message: text.removePeerMessage,
        cancelText: text.cancel,
        confirmText: text.remove,
      },
    });
  }

  if (denied.value !== undefined) {
    return <MaintainerDenied message={denied.value} />;
  }
  const failure = loadError.value;
  const current = page.value;
  if (!current) {
    return failure === undefined
      ? <Skeleton />
      : <LoadError message={failure} onRetry={() => void loadEntries(null)} />;
  }

  const { ref, preview } = draft;
  const hint = scope === "group" && draft.raw.trimStart().startsWith("@") ? text.numericIDOnly : "";
  const message = addError.value || hint || (preview?.kind === "error" ? preview.message : "");
  const readyPeer = preview?.kind === "ready" ? preview.peer : undefined;
  const peerTypes = { group: text.peerGroup, channel: text.peerChannel, user: text.peerUser };
  const peerType = readyPeer?.type && peerTypes[readyPeer.type];
  const peerDetails = readyPeer?.name ? [peerType, readyPeer.id].filter(Boolean).join(" · ") : peerType;
  const busy = loading.value || saving.value;
  // Adding waits for the preview so the user sees who is added; after "not found" or an error the ID can still be added.
  const canAdd = !busy && preview !== undefined && (readyPeer !== undefined || ref?.kind === "id");
  const placeholder = scope === "group" ? text.peerID : text.globalPeerRef;
  const next = current.next;
  return (
    <>
      <PageTitle>{title}</PageTitle>
      <Section header={text.add} footer={footer}>
        <form class="settings-cell settings-peer-input-row" onSubmit={(event) => {
          event.preventDefault();
          if (canAdd) {
            addPeer();
          }
        }}>
          <input
            class="settings-text-input"
            type="text"
            inputMode={scope === "group" ? "numeric" : "text"}
            aria-label={placeholder}
            aria-describedby={message ? errorID : undefined}
            aria-invalid={Boolean(message) || undefined}
            placeholder={placeholder}
            value={draft.raw}
            disabled={saving.value}
            onInput={(event) => {
              const raw = event.currentTarget.value;
              input.value = { raw, ref: parsePeerRef(raw, scope) };
              addError.value = "";
            }}
          />
          <button class="settings-peer-action" type="submit" disabled={!canAdd}>{text.add}</button>
        </form>
        {ref && !preview && <Cell title={<span role="status">{text.peerLookupPending}</span>} />}
        {readyPeer && <Cell title={peerTitle(readyPeer)} subtitle={peerDetails} />}
        {preview?.kind === "missing" && <Cell title={text.peerNotFound} />}
        {message && <p class="settings-field-error" id={errorID} role="alert">{message}</p>}
      </Section>
      <Section header={text.lists}>
        {current.entries.length === 0 && next === null && <Cell title={text.emptyList} />}
        {current.entries.map(entry => (
          <Cell
            key={entry.id}
            class={entered.value === entry.id ? "settings-peer-row settings-row-enter" : "settings-peer-row"}
            {...formatPeerRow(entry, scope, text)}
            value={<button class="settings-peer-action" type="button" data-tone="danger" disabled={busy}
              onClick={() => removePeer(entry)}>{text.remove}</button>}
          />
        ))}
        {next !== null && <Cell class="settings-peer-more" title={failure === undefined ? text.loadMore : text.retry} tone="link" disabled={busy}
          onClick={() => void loadEntries(next)} />}
        {failure !== undefined && <p class="settings-field-error" role="alert">{failure}</p>}
        {removeError.value && <p class="settings-field-error" role="alert">{removeError.value}</p>}
      </Section>
    </>
  );
}
