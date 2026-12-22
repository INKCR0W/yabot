import { useSignal } from "@preact/signals";
import { Fragment } from "preact";
import { useContext, useEffect, useId, useMemo, useRef } from "preact/hooks";
import type { APIResult } from "../../shared/api";
import { tg } from "../../shared/tg";
import type { ConfirmationPopup } from "../../shared/tg";
import { Cell, Section } from "../components";
import { ListSkeleton, MoreCell, NameTitle, RefreshFailed } from "../components/loading";
import { createNames, namesPath } from "../names";
import type { NamesResponse } from "../names";
import type { ListKind } from "../nav";
import { createPager } from "../pager";
import { addablePeerID, formatPeerRow, needsName, parsePeerRef, peerTitle, removalMessage } from "../peer-list";
import type { PeerListEntry, PeerListPage, PeerPreview, PeerRef, PreviewPeer } from "../peer-list";
import { call, chatPath, EntryContext, isTop, saving, useNavigate } from "../store";
import { settingsText } from "../text";
import { AdminPicker } from "./admin-picker";
import { LoadError, MaintainerDenied, PageTitle } from "./common";

type ListProps = {
  path: string;
  peersPath: string;
  namesPath: string;
  title: string;
  chatID?: number;
  // Offers the group admins to choose from.
  adminsPath?: string;
};

type Input = { raw: string; ref?: PeerRef; preview?: PeerPreview };
type EditSource = "input" | "admins" | "list";
type Edit = { method: "PUT" | "DELETE"; id: number; source: EditSource; popup?: ConfirmationPopup };

const previewDelayMs = 400;

export function ListsPage({ chatID, list }: { chatID: number; list: ListKind }) {
  const text = settingsText();
  return (
    <PeerList
      path={chatPath(chatID, `/${list}`)}
      peersPath={chatPath(chatID, "/peers")}
      namesPath={chatPath(chatID, "/names")}
      title={text[list]}
      chatID={chatID}
      adminsPath={list === "blacklist" ? undefined : chatPath(chatID, "/admins")}
    />
  );
}

export function GlobalBlacklistPage() {
  return (
    <PeerList
      path="/api/v1/maintainer/blacklist"
      peersPath="/api/v1/maintainer/peers"
      namesPath="/api/v1/maintainer/names"
      title={settingsText().globalBlacklist}
    />
  );
}

const firstPageRows = 6;

function appendEntries(current: PeerListPage, page: PeerListPage): PeerListPage {
  return { entries: [...current.entries, ...page.entries], next: page.next };
}

function PeerList({ path, peersPath, namesPath: namesBase, title, chatID, adminsPath }: ListProps) {
  const scope = chatID === undefined ? "global" : "group";
  const text = settingsText();
  const origin = useContext(EntryContext);
  const navigate = useNavigate();
  const errorID = useId();
  const skeletonShown = useRef(false);
  const denied = useSignal<string | undefined>(undefined);
  const editError = useSignal<{ source: EditSource; id: number; message: string } | undefined>(undefined);
  const input = useSignal<Input>({ raw: "" });
  const entered = useSignal<number | undefined>(undefined);
  // People added here, who may be on a page of the list that is not loaded.
  const addedIDs = useSignal<ReadonlySet<number>>(new Set());
  const inputRef = useRef<HTMLInputElement>(null);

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

  const { pager, names } = useMemo(() => {
    const pager = createPager<PeerListPage, number>({
      fetch: (after) => call<PeerListPage>("GET", `${path}${after === null ? "" : `?after=${after}`}`),
      append: appendEntries,
      active: () => !saving.value && isTop(origin),
      handled: handleAccessError,
    });
    const names = createNames((ids, signal) =>
      call<NamesResponse>("GET", namesPath(namesBase, ids), undefined, undefined, signal));
    return { pager, names };
  }, [path]);
  const page = pager.page;
  const loading = pager.loading;

  useEffect(() => {
    void pager.load(null);
    const stop = tg.onActivated(() => void pager.load(null));
    return () => {
      stop();
      names.dispose();
    };
  }, [pager]);

  async function previewInput(draft: Input, ref: NonNullable<Input["ref"]>) {
    if (input.value !== draft || !isTop(origin)) {
      return;
    }
    const result = await call<PreviewPeer>("GET", `${peersPath}/${encodeURIComponent(ref.value)}`);
    if (input.value !== draft || !isTop(origin)) {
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
    if (loading.value !== undefined || saving.value || !isTop(origin)) {
      return;
    }
    const { method, id, source } = edit;
    let added = false;
    saving.value = true;
    try {
      if (edit.popup && !(await tg.showPopup(edit.popup))) {
        return;
      }
      if (!isTop(origin)) {
        return;
      }
      editError.value = undefined;
      const result = await call(method, `${path}/${id}`);
      if (!isTop(origin)) {
        return;
      }
      if (!result.ok) {
        if (handleAccessError(result)) {
          return;
        }
        editError.value = { source, id, message: result.message };
        return;
      }
      if (method === "PUT") {
        entered.value = id;
        addedIDs.value = new Set(addedIDs.value).add(id);
        if (source === "input") {
          input.value = { raw: "" };
        }
        added = true;
      } else {
        const current = page.value;
        page.value = current && { ...current, entries: current.entries.filter(entry => entry.id !== id) };
        addedIDs.value = new Set([...addedIDs.value].filter(addedID => addedID !== id));
      }
    } finally {
      saving.value = false;
    }
    // The server decides where the new entry goes; pages loaded after the first are dropped.
    if (added) {
      if (source === "input") {
        // The input is re-enabled on the next render.
        requestAnimationFrame(() => inputRef.current?.focus());
      }
      await pager.load(null);
    }
  }

  function addPeer(id: number) {
    const { preview } = input.value;
    const peer = preview?.kind === "ready" ? preview.peer : undefined;
    const isChat = scope === "global" && (id < 0 || peer?.type === "group" || peer?.type === "channel");
    void editPeer({
      method: "PUT",
      id,
      source: "input",
      popup: isChat ? {
        title: text.banChatTitle,
        message: text.banChatMessage,
        cancelText: text.cancel,
        confirmText: text.ban,
      } : undefined,
    });
  }

  function removePeer(entry: PeerListEntry) {
    void editPeer({
      method: "DELETE",
      id: entry.id,
      source: "list",
      popup: {
        message: removalMessage(entry, names.names.value.get(entry.id)?.name, text.removePeerTitle),
        cancelText: text.cancel,
        confirmText: text.remove,
      },
    });
  }

  if (denied.value !== undefined) {
    return <MaintainerDenied message={denied.value} />;
  }
  const current = page.value;
  const firstError = pager.firstError.value;
  if (!current && firstError !== undefined) {
    return <LoadError message={firstError} onRetry={() => void pager.load(null)} />;
  }

  const { ref, preview } = draft;
  const hint = scope === "group" && draft.raw.trim() !== "" && !ref ? text.numericIDOnly : "";
  const addError = editError.value?.source === "input" ? editError.value.message : "";
  const message = addError || hint || (preview?.kind === "error" ? preview.message : "");
  const readyPeer = preview?.kind === "ready" ? preview.peer : undefined;
  const peerTypes = { group: text.peerGroup, channel: text.peerChannel, user: text.peerUser };
  const peerType = readyPeer?.type && peerTypes[readyPeer.type];
  const peerDetails = readyPeer?.name ? [peerType, readyPeer.id].filter(Boolean).join(" · ") : peerType;
  const busy = loading.value !== undefined || saving.value;
  const addID = busy ? undefined : addablePeerID(ref, preview);
  const placeholder = scope === "group" ? text.peerID : text.globalPeerRef;
  const moreError = pager.moreError.value;
  const more = moreError?.cursor ?? current?.next ?? undefined;
  const refreshError = pager.refreshError.value;
  const idEntry = (
    <Section header={adminsPath ? text.enterPeerID : text.add}>
      <form class="settings-cell settings-peer-input-row" onSubmit={(event) => {
        event.preventDefault();
        if (addID !== undefined) {
          addPeer(addID);
        }
      }}>
        <input
          ref={inputRef}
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
            if (editError.value?.source === "input") {
              editError.value = undefined;
            }
          }}
        />
        <button class="settings-peer-action" type="submit" disabled={addID === undefined}>{text.add}</button>
      </form>
      {ref && !preview && <Cell title={<span role="status">{text.peerLookupPending}</span>} />}
      {readyPeer && <Cell title={peerTitle(readyPeer)} subtitle={peerDetails} ellipsis={Boolean(readyPeer.name)} />}
      {preview?.kind === "missing" && <Cell title={text.peerNotFound} />}
      {message && <p class="settings-field-error" id={errorID} role="alert">{message}</p>}
    </Section>
  );
  const entries = (
    <>
      {refreshError !== undefined && <RefreshFailed onRetry={() => void pager.load(null)} disabled={busy} />}
      {current === undefined
        ? <ListSkeleton rows={firstPageRows} shown={skeletonShown} />
        : (
          <div class={skeletonShown.current ? "settings-fade-in" : undefined}>
            <Section header={text.lists}>
              {current.entries.length === 0 && more === undefined && <Cell title={text.emptyList} />}
              {current.entries.map(entry => {
                const name = names.names.value.get(entry.id);
                const row = formatPeerRow(entry, scope, text, Boolean(name?.name));
                const label = row.title ?? (name?.name ? peerTitle({ id: entry.id, ...name }) : String(entry.id));
                const error = editError.value?.source === "list" && editError.value.id === entry.id ? editError.value.message : "";
                return (
                  <Fragment key={entry.id}>
                    <Cell
                      class={entered.value === entry.id ? "settings-peer-row settings-row-enter" : "settings-peer-row"}
                      title={needsName(entry, scope) ? <NameTitle id={entry.id} names={names} /> : row.title}
                      subtitle={row.subtitle}
                      ellipsis={Boolean(entry.title || name?.name)}
                      value={<button class="settings-peer-action" type="button" data-tone="danger" disabled={busy}
                        aria-label={text.removePeerLabel(label)} onClick={() => removePeer(entry)}>{text.remove}</button>}
                    />
                    {error && <p class="settings-field-error" role="alert">{error}</p>}
                  </Fragment>
                );
              })}
              {more !== undefined && <MoreCell loading={loading.value === "more"} failed={moreError !== undefined}
                disabled={busy} onClick={() => void pager.load(more)} />}
              {moreError !== undefined && loading.value !== "more" &&
                <p class="settings-field-error" role="alert">{moreError.message}</p>}
            </Section>
          </div>
        )}
    </>
  );
  if (adminsPath === undefined) {
    return (
      <>
        <PageTitle>{title}</PageTitle>
        {idEntry}
        {entries}
      </>
    );
  }
  const listed = new Set([...current?.next || busy || refreshError !== undefined ? addedIDs.value : [], ...current?.entries.map(entry => entry.id) ?? []]);
  return (
    <>
      <PageTitle>{title}</PageTitle>
      {entries}
      <AdminPicker
        path={adminsPath}
        listed={listed}
        busy={busy}
        error={editError.value?.source === "admins" ? editError.value : undefined}
        handled={handleAccessError}
        onAdd={id => void editPeer({ method: "PUT", id, source: "admins" })}
      />
      {idEntry}
    </>
  );
}
