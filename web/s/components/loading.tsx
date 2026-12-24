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
        <div class="settings-cell" key={index} aria-hidden="true">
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
  stats?: boolean;
  header?: string;
  // Set once the skeleton has been on screen, so the content that replaces it can fade in.
  shown?: { current: boolean };
};

export function ListSkeleton({ rows, badge, stats, header, shown }: ListSkeletonProps) {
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
    <>
      {stats && (
        <div class="settings-section" aria-hidden="true">
          <div class="settings-section-header"><Bar class="settings-bar-header" /></div>
          <Bar class="stats-placeholder" />
        </div>
      )}
      <section class="settings-section" role="status" aria-label={text.loading}>
        <h2 class="settings-section-header">{header ?? <Bar class="settings-bar-header" />}</h2>
        <div class="settings-section-card">
          <SkeletonRows rows={rows} badge={badge} />
        </div>
        {slow.value && <p class="settings-slow-hint">{text.stillLoading}</p>}
      </section>
    </>
  );
}

// The name in a row title: a bar until the name is looked up, then the name, or the ID when there is none.
export function NameTitle({ id, names }: { id: number; names: Names }) {
  const resolved = names.names.value.get(id);
  const element = useRef<HTMLSpanElement>(null);
  const pending = !resolved;
  useEffect(() => {
    if (pending && element.current) {
      return names.observe(element.current, id);
    }
  }, [id, pending]);

  if (!resolved) {
    return <span class="settings-bar" style={{ width: `${45 + (id % 4) * 8}%` }} aria-hidden="true" ref={element} />;
  }
  if (!resolved.name) {
    return <span class="settings-name-id settings-fade-in">{id}</span>;
  }
  return <span class="settings-fade-in">{peerTitle({ id, ...resolved })}</span>;
}

type MoreCellProps = {
  loading: boolean;
  failed: boolean;
  disabled?: boolean;
  badge?: boolean;
  // Also loads when the row comes near the view. After a failure only a tap loads.
  auto?: boolean;
  onClick: () => void;
};

// The next page starts loading this far before its place in the list is reached.
const preloadMargin = "1600px 0px";

// Load more: shows progress in place and the shape of the rows to come.
export function MoreCell({ loading, failed, disabled, badge, auto, onClick }: MoreCellProps) {
  const text = settingsText();
  const label = useRef<HTMLSpanElement>(null);
  const waiting = Boolean(auto) && !loading && !failed && !disabled;
  useEffect(() => {
    if (!waiting || !label.current || typeof IntersectionObserver === "undefined") {
      return;
    }
    const observer = new IntersectionObserver((entries) => {
      if (entries.some(entry => entry.isIntersecting)) {
        observer.disconnect();
        onClick();
      }
    }, { rootMargin: preloadMargin });
    observer.observe(label.current);
    return () => observer.disconnect();
  }, [waiting]);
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
  return <Cell class="settings-peer-more" title={<span ref={label}>{failed ? text.retry : text.loadMore}</span>} tone="link" disabled={disabled} onClick={onClick} />;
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
