import { useEffect, useId, useRef, useState, type KeyboardEvent } from "react";

// ActionMenu is a toolbar's small "+" menu (the Documents Path header's
// CreateMenu, generalised): a button that opens a list of actions, so a pane's
// occasional actions take one toolbar slot instead of a stacked form each.

export interface ActionMenuItem {
  key: string;
  label: string;
  title?: string;
  run: () => void;
}

export default function ActionMenu({
  label,
  items,
}: {
  // label is the button's accessible name ("Add").
  label: string;
  items: ActionMenuItem[];
}) {
  const [openAt, setOpenAt] = useState<number | null>(null);
  const open = openAt !== null;
  const rootRef = useRef<HTMLDivElement>(null);
  const buttonRef = useRef<HTMLButtonElement>(null);
  const itemRefs = useRef<(HTMLButtonElement | null)[]>([]);
  const menuId = useId();

  useEffect(() => {
    if (openAt !== null) itemRefs.current[openAt]?.focus();
  }, [openAt]);

  useEffect(() => {
    if (!open) return;
    const onDown = (e: MouseEvent) => {
      if (rootRef.current && !rootRef.current.contains(e.target as Node)) setOpenAt(null);
    };
    document.addEventListener("mousedown", onDown);
    return () => document.removeEventListener("mousedown", onDown);
  }, [open]);

  const close = () => {
    setOpenAt(null);
    buttonRef.current?.focus();
  };

  const onItemKeyDown = (e: KeyboardEvent<HTMLButtonElement>, i: number) => {
    const n = items.length;
    if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      e.preventDefault();
      itemRefs.current[(i + (e.key === "ArrowDown" ? 1 : -1) + n) % n]?.focus();
    } else if (e.key === "Escape") {
      e.preventDefault();
      close();
    } else if (e.key === "Tab") {
      setOpenAt(null);
    }
  };

  return (
    <div className="mv-menu" ref={rootRef}>
      <button
        ref={buttonRef}
        type="button"
        className={`mv-icon-btn${open ? " active" : ""}`}
        title={label}
        aria-label={label}
        aria-haspopup="menu"
        aria-expanded={open}
        aria-controls={open ? menuId : undefined}
        onClick={() => setOpenAt(open ? null : 0)}
        onKeyDown={(e) => {
          if (e.key === "ArrowDown") {
            e.preventDefault();
            setOpenAt(0);
          } else if (e.key === "Escape" && open) {
            e.preventDefault();
            setOpenAt(null);
          }
        }}
      >
        +
      </button>
      {open && (
        <div className="mv-menu-list" role="menu" id={menuId} aria-label={label}>
          {items.map((it, i) => (
            <button
              key={it.key}
              ref={(el) => {
                itemRefs.current[i] = el;
              }}
              type="button"
              role="menuitem"
              title={it.title}
              onKeyDown={(e) => onItemKeyDown(e, i)}
              onClick={() => {
                setOpenAt(null);
                it.run();
              }}
            >
              {it.label}
            </button>
          ))}
        </div>
      )}
    </div>
  );
}
