import { useEffect, useState, type CSSProperties, type KeyboardEvent, type ReactNode } from "react";
import { useMvT } from "../i18n/text";

// The two-pane console's shared parts, kept in step with @loomcycle/explorer's
// (components/Pane + components/TreeRow) so the Memory page reads like the
// Documents page. Copied rather than imported: this package has no dependency
// on the explorer, and its classes stay scoped under .loomcycle-memory-view.

export type MvIconKind =
  | "tree"
  | "collapse-left"
  | "folder"
  | "key"
  | "subject"
  | "fact"
  | "reload"
  | "search"
  | "pause"
  | "play"
  | "clear"
  | "close";

// MvIcon draws the rail, toolbar and row icons as stroke-only SVG in
// currentColor at one size, so they follow the theme and every row's name
// starts at the same offset.
export function MvIcon({ kind }: { kind: MvIconKind }) {
  return (
    <svg
      className="mv-svg"
      width="16"
      height="16"
      viewBox="0 0 16 16"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.3"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
      focusable="false"
    >
      {ICON_PATHS[kind]}
    </svg>
  );
}

const ICON_PATHS: Record<MvIconKind, ReactNode> = {
  tree: <path d="M1.75 4.25v8a1 1 0 0 0 1 1h10.5a1 1 0 0 0 1-1v-6.5a1 1 0 0 0-1-1H8L6.5 3.25H2.75a1 1 0 0 0-1 1z" />,
  "collapse-left": <path d="M10 3.5L5.5 8l4.5 4.5" />,
  folder: <path d="M1.75 4.25v8a1 1 0 0 0 1 1h10.5a1 1 0 0 0 1-1v-6.5a1 1 0 0 0-1-1H8L6.5 3.25H2.75a1 1 0 0 0-1 1z" />,
  key: (
    <>
      <circle cx="5.5" cy="10.5" r="2.75" />
      <path d="M7.5 8.5l5.75-5.75M11 5l1.75 1.75M9.5 6.5l1.25 1.25" />
    </>
  ),
  subject: (
    <>
      <ellipse cx="8" cy="3.75" rx="5.25" ry="2" />
      <path d="M2.75 3.75v8.5c0 1.1 2.35 2 5.25 2s5.25-.9 5.25-2v-8.5M2.75 8c0 1.1 2.35 2 5.25 2s5.25-.9 5.25-2" />
    </>
  ),
  fact: (
    <>
      <path d="M9.25 1.75h-5a1 1 0 0 0-1 1v10.5a1 1 0 0 0 1 1h7.5a1 1 0 0 0 1-1v-8.25z" />
      <path d="M9.25 1.75v3.5h3.5M5.5 8.5h5M5.5 11h3.5" />
    </>
  ),
  reload: (
    <>
      <path d="M13.25 8a5.25 5.25 0 1 1-1.54-3.71" />
      <path d="M13.25 2.5v3h-3" />
    </>
  ),
  search: (
    <>
      <circle cx="7" cy="7" r="4.25" />
      <path d="M10.25 10.25l3.5 3.5" />
    </>
  ),
  pause: <path d="M5.5 3.5v9M10.5 3.5v9" />,
  play: <path d="M5 3.25v9.5L12.5 8z" />,
  clear: (
    <>
      <path d="M2.75 4.25h10.5M6.25 4.25V2.75h3.5v1.5" />
      <path d="M4 4.25l.75 9h6.5l.75-9" />
    </>
  ),
  close: <path d="M4 4l8 8M12 4l-8 8" />,
};

// CollapseButton hides the left pane. `label` is the whole action ("Collapse
// the fact list"), translated by the caller: the pane's name inflects.
export function CollapseButton({ label, onClick }: { label: string; onClick: () => void }) {
  return (
    <button type="button" className="mv-icon-btn mv-collapse" onClick={onClick} aria-label={label} title={label}>
      <MvIcon kind="collapse-left" />
    </button>
  );
}

// PaneRail is the collapsed left pane: one button with the pane's icon (and a
// count, when there is one) that opens it again. `label` is the whole action
// ("Show the fact list"); `countLabel` says what the count counts.
export function PaneRail({
  label,
  count,
  countLabel,
  onExpand,
}: {
  label: string;
  count?: string;
  countLabel?: string;
  onExpand: () => void;
}) {
  const t = useMvT();
  const ariaLabel = count !== undefined && countLabel ? t("pane.withCount", { label, counted: countLabel }) : label;
  return (
    <div className="mv-rail">
      <button
        type="button"
        className="mv-rail-button"
        onClick={onExpand}
        aria-label={ariaLabel}
        title={label}
        aria-expanded={false}
      >
        <MvIcon kind="tree" />
        {count !== undefined && <span className="mv-rail-count">{count}</span>}
      </button>
    </div>
  );
}

// usePersistedFlag is a boolean remembered in localStorage (the pane's
// collapsed state). Storage can be absent or throw (private windows, blocked
// site data), so every access falls back to the default.
export function usePersistedFlag(key: string, initial = false): [boolean, (v: boolean) => void] {
  const [v, setV] = useState<boolean>(() => {
    try {
      const s = localStorage.getItem(key);
      return s === null ? initial : s === "1";
    } catch {
      return initial;
    }
  });
  useEffect(() => {
    try {
      localStorage.setItem(key, v ? "1" : "0");
    } catch {
      // Not remembered; the pane still works for this visit.
    }
  }, [key, v]);
  return [v, setV];
}

export interface TreeItemProps {
  depth: number;
  expandable: boolean;
  expanded: boolean;
  onToggle: () => void;
  selected: boolean;
  onSelect: () => void;
  // tabbable: this row is the tree's one tab stop.
  tabbable: boolean;
  icon?: ReactNode;
  name: ReactNode;
  title?: string;
  marks?: ReactNode;
  count?: ReactNode;
  className?: string;
  children?: ReactNode;
}

// TreeItem is one treeitem — a single 28px line on a fixed grid (indent ×
// depth | caret | icon | name | marks | count) — and, when expanded, its
// children. The whole row selects; the caret only folds.
export function TreeItem({
  depth,
  expandable,
  expanded,
  onToggle,
  selected,
  onSelect,
  tabbable,
  icon,
  name,
  title,
  marks,
  count,
  className,
  children,
}: TreeItemProps) {
  const t = useMvT();
  const isOpen = expandable && expanded;
  return (
    <li
      className={`etree-node${className ? ` ${className}` : ""}`}
      role="treeitem"
      aria-level={depth + 1}
      aria-selected={selected}
      aria-expanded={expandable ? isOpen : undefined}
      tabIndex={tabbable ? 0 : -1}
    >
      <div
        className="etree-row"
        style={{ "--etree-depth": depth } as CSSProperties}
        title={title}
        onClick={onSelect}
      >
        <button
          type="button"
          className="etree-caret"
          tabIndex={-1}
          aria-label={isOpen ? t("pane.collapse") : t("pane.expand")}
          aria-expanded={expandable ? isOpen : undefined}
          disabled={!expandable}
          onClick={(e) => {
            e.stopPropagation();
            if (expandable) onToggle();
          }}
        >
          {expandable && (
            <svg width="10" height="10" viewBox="0 0 10 10" aria-hidden="true" focusable="false">
              <path d="M3.5 2l3 3-3 3" fill="none" stroke="currentColor" strokeWidth="1.4" strokeLinecap="round" strokeLinejoin="round" />
            </svg>
          )}
        </button>
        <span className="etree-icon">{icon}</span>
        <span className="etree-name">{name}</span>
        {marks}
        {count}
      </div>
      {isOpen && children !== undefined && (
        <ul className="etree-children" role="group">
          {children}
        </ul>
      )}
    </li>
  );
}

// TreeCount is a row's right-aligned count. The visible text is the compact
// figure; the label says what it counts, and whether it is a floor.
export function TreeCount({ text, label }: { text: string; label: string }) {
  return (
    <span className={`etree-count${text.endsWith("+") ? " capped" : ""}`} aria-label={label} title={label}>
      {text}
    </span>
  );
}

// treeKeyDown is the tree's keyboard handler (the explorer's, unchanged): up /
// down move, right opens or steps in, left closes or steps out, Home / End
// jump, Enter / Space select, a letter jumps to the next row starting with it.
export function treeKeyDown(e: KeyboardEvent<HTMLElement>) {
  const item = e.target as HTMLElement;
  if (item.getAttribute("role") !== "treeitem" || !e.currentTarget.contains(item)) return;
  const items = Array.from(e.currentTarget.querySelectorAll<HTMLElement>('[role="treeitem"]'));
  const at = items.indexOf(item);
  const row = item.querySelector<HTMLElement>(":scope > .etree-row");
  const caret = row?.querySelector<HTMLButtonElement>(":scope > .etree-caret");
  const expanded = item.getAttribute("aria-expanded");
  const move = (to: HTMLElement | undefined | null) => to?.focus();
  switch (e.key) {
    case "ArrowDown":
      move(items[at + 1]);
      break;
    case "ArrowUp":
      move(items[at - 1]);
      break;
    case "Home":
      move(items[0]);
      break;
    case "End":
      move(items[items.length - 1]);
      break;
    case "ArrowRight":
      if (expanded === "false") caret?.click();
      else if (expanded === "true") move(item.querySelector<HTMLElement>(':scope > [role="group"] > [role="treeitem"]'));
      else return;
      break;
    case "ArrowLeft":
      if (expanded === "true") caret?.click();
      else move(item.parentElement?.closest<HTMLElement>('[role="treeitem"]'));
      break;
    case "Enter":
    case " ":
      row?.click();
      break;
    default: {
      if (e.key.length !== 1 || e.ctrlKey || e.metaKey || e.altKey) return;
      const ch = e.key.toLowerCase();
      const order = [...items.slice(at + 1), ...items.slice(0, at + 1)];
      move(
        order.find((el) =>
          el.querySelector(":scope > .etree-row > .etree-name")?.textContent?.trim().toLowerCase().startsWith(ch),
        ),
      );
    }
  }
  e.preventDefault();
  e.stopPropagation();
}

// Crumb is one breadcrumb segment of a detail header. A segment with onClick
// is a button that selects that level in the tree.
export interface Crumb {
  label: string;
  title?: string;
  onClick?: () => void;
}

// DetailHeader is the right pane's one header line, like the document
// viewer's: the breadcrumb, then the actions on the right. The last crumb is
// the current item.
export function DetailHeader({ crumbs, actions }: { crumbs: Crumb[]; actions?: ReactNode }) {
  const t = useMvT();
  return (
    <div className="mv-detail-header">
      <nav className="mv-crumbs" aria-label={t("pane.breadcrumb")}>
        <ol>
          {crumbs.map((c, i) => {
            const last = i === crumbs.length - 1;
            return (
              <li key={i} className={last ? "current" : undefined}>
                {c.onClick && !last ? (
                  <button type="button" onClick={c.onClick} title={c.title ?? c.label}>
                    {c.label}
                  </button>
                ) : (
                  <span title={c.title ?? c.label} aria-current={last ? "page" : undefined}>
                    {c.label}
                  </span>
                )}
              </li>
            );
          })}
        </ol>
      </nav>
      {actions && <div className="mv-detail-actions">{actions}</div>}
    </div>
  );
}

// MetaGrid is the detail's compact label | value grid. A row whose value is
// null is left out, so optional fields need no conditionals at the call site.
export function MetaGrid({ rows }: { rows: [string, ReactNode | null | undefined][] }) {
  const shown = rows.filter(([, v]) => v !== null && v !== undefined && v !== false);
  if (shown.length === 0) return null;
  return (
    <dl className="mv-meta-grid">
      {shown.map(([k, v]) => (
        <div key={k}>
          <dt>{k}</dt>
          <dd>{v}</dd>
        </div>
      ))}
    </dl>
  );
}
