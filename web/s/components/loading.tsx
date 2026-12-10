import { useEffect, useRef } from "preact/hooks";
import type { Names } from "../names";
import { peerTitle } from "../peer-list";
import { useDelay } from "../store";
import { settingsText } from "../text";
import { Cell } from "./index";

// The first-load skeleton appears only when the data takes longer than the page transition.
const skeletonDelayMs = 200;
const slowDelayMs = 2000;

function Bar({ width, class: className }: { width?: string; class?: string }) {
  return <span class={className ? `settings-bar ${className}` : "settings-bar"} style={width ? { width } : undefined} aria-hidden="true" />;
}

// Rows shaped like the real ones: a title line, a subtitle line and, with badge, a status pill.
export function SkeletonRows({ rows, badge }: { rows: number; badge?: boolean }) {
  return (
    <>
      {Array.from({ length: rows }, (_, index) => (
        <div class="settings-cell settings-skeleton-row" key={index} aria-hidden="true">
          <span class="settings-cell-main">
            <span class="settings-cell-title"><Bar width={`${50 + (index % 3) * 8}%`} /></span>
            <span class="settings-cell-subtitle"><Bar width={`${30 + (index % 2) * 10}%`} /></span>
          </span>
          {badge && <span class="settings-cell-value"><Bar class="settings-bar-pill" /></span>}
        </div>
      ))}
    </>
  );
}

type ListSkeletonProps = {
  rows: number;
  badge?: boolean;
  avatar?: boolean;
  header?: string;
  // Set once the skeleton has been on screen, so the content that replaces it can fade in.
  shown?: { current: boolean };
};

export function ListSkeleton({ rows, badge, avatar, header, shown }: ListSkeletonProps) {
  const text = settingsText();
  const visible = useDelay(skeletonDelayMs);
  const slow = useDelay(slowDelayMs);
  if (!visible.value) {
    return null;
  }
  if (shown) {
    shown.current = true;
  }
  return (
    <section class="settings-section" role="status" aria-label={text.loading}>
      <h2 class="settings-section-header">{header ?? <Bar class="settings-bar-header" />}</h2>
      <div class="settings-section-card">
        {avatar
          ? Array.from({ length: rows }, (_, index) => (
            <div class="settings-cell settings-skeleton-row" key={index} aria-hidden="true">
              <span class="settings-bar settings-bar-avatar" />
              <span class="settings-cell-main">
                <span class="settings-cell-title"><Bar width={`${55 + (index % 2) * 10}%`} /></span>
                <span class="settings-cell-subtitle"><Bar width="30%" /></span>
              </span>
            </div>
          ))
          : <SkeletonRows rows={rows} badge={badge} />}
      </div>
      {slow.value && <p class="settings-slow-hint">{text.stillLoading}</p>}
    </section>
  );
}

// The name in a row title: a bar until the name is looked up, then the name, or the ID when there is none.
// A name kept from the last visit shows at once and is looked up again once its row is in view.
export function NameTitle({ id, names }: { id: number; names: Names }) {
  const resolved = names.names.value.get(id);
  const element = useRef<HTMLSpanElement>(null);
  const stale = !resolved?.fresh;
  useEffect(() => {
    if (stale && element.current) {
      return names.observe(element.current, id);
    }
  }, [id, stale]);

  if (!resolved) {
    return <span class="settings-bar" style={{ width: `${45 + (id % 4) * 8}%` }} aria-hidden="true" ref={element} />;
  }
  const fade = resolved.fresh ? " settings-fade-in" : "";
  if (!resolved.name) {
    return <span class={`settings-name-id${fade}`} ref={element}>{id}</span>;
  }
  return <span class={fade.trim() || undefined} ref={element}>{peerTitle({ id, ...resolved })}</span>;
}

type MoreCellProps = {
  loading: boolean;
  failed: boolean;
  disabled?: boolean;
  badge?: boolean;
  onClick: () => void;
};

// Load more: shows progress in place and the shape of the rows to come.
export function MoreCell({ loading, failed, disabled, badge, onClick }: MoreCellProps) {
  const text = settingsText();
  if (loading) {
    return (
      <>
        <div class="settings-cell settings-peer-more" role="status">
          <span class="settings-cell-main settings-more-loading">
            <span class="settings-inline-spinner" aria-hidden="true" />{text.loadingMore}
          </span>
        </div>
        <SkeletonRows rows={3} badge={badge} />
      </>
    );
  }
  return <Cell class="settings-peer-more" title={failed ? text.retry : text.loadMore} tone="link" disabled={disabled} onClick={onClick} />;
}

export function RefreshFailed({ onRetry, disabled }: { onRetry: () => void; disabled?: boolean }) {
  const text = settingsText();
  return (
    <button class="settings-refresh-failed" type="button" disabled={disabled} onClick={onRetry}>
      <span role="alert">{text.refreshFailed}</span>
      <span class="settings-refresh-retry">{text.retry}</span>
    </button>
  );
}
