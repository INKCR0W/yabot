import { useSignal } from "@preact/signals";
import { Fragment } from "preact";
import { useEffect } from "preact/hooks";
import { tg } from "../../shared/tg";
import { Cell, Section } from "../components";
import { SkeletonRows } from "../components/loading";
import { filterAdmins } from "../peer-list";
import type { Peer } from "../peer-list";
import { call, useLoad } from "../store";
import type { Failure, Load } from "../store";
import { settingsText } from "../text";

type AdminPickerProps = {
  path: string;
  listed: ReadonlySet<number>;
  busy: boolean;
  error?: { id: number; message: string };
  handled: (failure: Failure) => boolean;
  onAdd: (id: number) => void;
};

type AdminsResponse = { admins: Peer[] };

export function AdminPicker({ path, handled, ...rows }: AdminPickerProps) {
  const { load, reload, refresh } = useLoad(() => call<AdminsResponse>("GET", path), path, handled);
  useEffect(() => tg.onActivated(() => void refresh()), [path]);
  return (
    <Section header={settingsText().chooseFromAdmins}>
      <AdminRows {...rows} state={load.value} onRetry={() => void reload()} />
    </Section>
  );
}

type AdminRowsProps = Omit<AdminPickerProps, "path" | "handled"> & { state: Load<AdminsResponse>; onRetry: () => void };

function AdminRows({ state, listed, busy, error, onAdd, onRetry }: AdminRowsProps) {
  const text = settingsText();
  const query = useSignal("");
  if (state.status === "loading") {
    return <div role="status" aria-label={text.loading}><SkeletonRows rows={3} /></div>;
  }
  if (state.status === "error") {
    return (
      <>
        <Cell title={text.loadFailed} subtitle={<span role="alert">{state.message}</span>} />
        <Cell class="settings-peer-more" title={text.retry} tone="link" onClick={onRetry} />
      </>
    );
  }
  const { admins } = state.data;
  if (admins.length === 0) {
    return <Cell title={text.noOtherAdmins} />;
  }
  const matching = filterAdmins(admins, query.value);
  return (
    <>
      <div class="settings-cell settings-peer-input-row">
        <input class="settings-text-input settings-peer-search" type="text" aria-label={text.searchAdmins} placeholder={text.searchAdmins}
          value={query.value} onInput={(event) => { query.value = event.currentTarget.value; }} />
      </div>
      {matching.length === 0 && <Cell title={<span role="status">{text.noMatchingAdmins}</span>} />}
      {matching.map(({ id, name, username }) => (
        <Fragment key={id}>
          <Cell
            class="settings-peer-row"
            title={name || id}
            subtitle={[username && `@${username}`, name && id].filter(Boolean).join(" · ") || undefined}
            ellipsis
            value={listed.has(id)
              ? <span class="settings-badge settings-peer-added" data-tone="ok" role="status">{text.added}</span>
              : <button class="settings-peer-action" type="button" disabled={busy}
                aria-label={text.addPeerLabel(name || String(id))} onClick={() => onAdd(id)}>{text.add}</button>}
          />
          {error?.id === id && <p class="settings-field-error" role="alert">{error.message}</p>}
        </Fragment>
      ))}
    </>
  );
}
