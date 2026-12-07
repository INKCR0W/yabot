import { useSignal } from "@preact/signals";
import { Fragment } from "preact";
import { useContext, useEffect, useId } from "preact/hooks";
import type { APIResult } from "../../shared/api";
import { tg } from "../../shared/tg";
import type { ConfirmationPopup } from "../../shared/tg";
import { Cell, Section, Skeleton } from "../components";
import type { ListKind } from "../nav";
import { addablePeerID, formatPeerRow, moreCursor, parsePeerRef, peerTitle } from "../peer-list";
import type { LoadFailure, PeerListEntry, PeerListPage, PeerPreview, PeerRef, PreviewPeer } from "../peer-list";
import { call, chatPath, EntryContext, expired, saving, stack, useNavigate } from "../store";
import { settingsText } from "../text";
import { LoadError, MaintainerDenied, PageTitle } from "./common";

type ListProps = {
  path: string;
  peersPath: string;
  title: string;
  chatID?: number;
};

type Input = { raw: string; ref?: PeerRef; preview?: PeerPreview };
type Edit = { method: "PUT" | "DELETE"; id: number; popup?: ConfirmationPopup };

const previewDelayMs = 400;
const maxPopupTitleLength = 64;

export function ListsPage({ chatID, list }: { chatID: number; list: ListKind }) {
  const text = settingsText();
  return (
    <PeerList
      path={chatPath(chatID, `/${list}`)}
      peersPath={chatPath(chatID, "/peers")}
      title={text[list]}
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

function PeerList({ path, peersPath, title, chatID }: ListProps) {
  const scope = chatID === undefined ? "global" : "group";
  const text = settingsText();
  const origin = useContext(EntryContext);
  const navigate = useNavigate();
  const errorID = useId();
  const page = useSignal<PeerListPage | undefined>(undefined);
  const loading = useSignal(false);
  const loadError = useSignal<LoadFailure | undefined>(undefined);
  const denied = useSignal<string | undefined>(undefined);
  const removeError = useSignal<{ id: number; message: string } | undefined>(undefined);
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
      page.value = current && after !== null
        ? { entries: [...current.entries, ...result.data.entries], next: result.data.next }
        : result.data;
    } else if (!handleAccessError(result)) {
      loadError.value = { message: result.message, after };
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
    let preview: PeerPreview;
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
    const { method, id } = edit;
    let added = false;
    saving.value = true;
    try {
      if (edit.popup && !(await tg.showPopup(edit.popup))) {
        return;
      }
      if (!isTop()) {
        return;
      }
      addError.value = "";
      removeError.value = undefined;
      const result = await call(method, `${path}/${id}`);
      if (!isTop()) {
        return;
      }
      if (!result.ok) {
        if (handleAccessError(result)) {
          return;
        }
        if (method === "PUT") {
          addError.value = result.message;
        } else {
          removeError.value = { id, message: result.message };
        }
        return;
      }
      const current = page.value;
      if (method === "PUT") {
        entered.value = id;
        input.value = { raw: "" };
        added = true;
      } else if (current) {
        page.value = { ...current, entries: current.entries.filter(entry => entry.id !== id) };
      }
    } finally {
      saving.value = false;
    }
    // The server decides where the new entry goes; pages loaded after the first are dropped.
    if (added) {
      await loadEntries(null);
    }
  }

  function addPeer(id: number) {
    const { preview } = input.value;
    const peer = preview?.kind === "ready" ? preview.peer : undefined;
    const isChat = scope === "global" && (id < 0 || peer?.type === "group" || peer?.type === "channel");
    void editPeer({
      method: "PUT",
      id,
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
      : <LoadError message={failure.message} onRetry={() => void loadEntries(failure.after)} />;
  }

  const { ref, preview } = draft;
  const hint = scope === "group" && draft.raw.trimStart().startsWith("@") ? text.numericIDOnly : "";
  const message = addError.value || hint || (preview?.kind === "error" ? preview.message : "");
  const readyPeer = preview?.kind === "ready" ? preview.peer : undefined;
  const peerTypes = { group: text.peerGroup, channel: text.peerChannel, user: text.peerUser };
  const peerType = readyPeer?.type && peerTypes[readyPeer.type];
  const peerDetails = readyPeer?.name ? [peerType, readyPeer.id].filter(Boolean).join(" · ") : peerType;
  const busy = loading.value || saving.value;
  const addID = busy ? undefined : addablePeerID(ref, preview);
  const placeholder = scope === "group" ? text.peerID : text.globalPeerRef;
  const next = current.next;
  const more = moreCursor(next, failure);
  return (
    <>
      <PageTitle>{title}</PageTitle>
      <Section header={text.add}>
        <form class="settings-cell settings-peer-input-row" onSubmit={(event) => {
          event.preventDefault();
          if (addID !== undefined) {
            addPeer(addID);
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
          <button class="settings-peer-action" type="submit" disabled={addID === undefined}>{text.add}</button>
        </form>
        {ref && !preview && <Cell title={<span role="status">{text.peerLookupPending}</span>} />}
        {readyPeer && <Cell title={peerTitle(readyPeer)} subtitle={peerDetails} />}
        {preview?.kind === "missing" && <Cell title={text.peerNotFound} />}
        {message && <p class="settings-field-error" id={errorID} role="alert">{message}</p>}
      </Section>
      <Section header={text.lists}>
        {current.entries.length === 0 && next === null && failure === undefined && <Cell title={text.emptyList} />}
        {current.entries.map(entry => {
          const row = formatPeerRow(entry, scope, text);
          const error = removeError.value?.id === entry.id ? removeError.value.message : "";
          return (
            <Fragment key={entry.id}>
              <Cell
                class={entered.value === entry.id ? "settings-peer-row settings-row-enter" : "settings-peer-row"}
                {...row}
                value={<button class="settings-peer-action" type="button" data-tone="danger" disabled={busy}
                  aria-label={text.removePeerLabel(row.title)} onClick={() => removePeer(entry)}>{text.remove}</button>}
              />
              {error && <p class="settings-field-error" role="alert">{error}</p>}
            </Fragment>
          );
        })}
        {more !== undefined && <Cell class="settings-peer-more" title={failure === undefined ? text.loadMore : text.retry} tone="link" disabled={busy}
          onClick={() => void loadEntries(more)} />}
        {failure !== undefined && <p class="settings-field-error" role="alert">{failure.message}</p>}
      </Section>
    </>
  );
}
