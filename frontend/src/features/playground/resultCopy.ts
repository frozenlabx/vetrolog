// Copy helpers for the query result table: turn selected rows, cells and
// columns into clipboard text, and track which rows are selected.

type Row = Record<string, unknown>;

/** Text for one value, as shown in the grid: NULL for null, JSON for objects. */
export function formatValue(value: unknown): string {
  if (value === null || value === undefined) return 'NULL';
  if (typeof value === 'object') return JSON.stringify(value);
  return String(value);
}

// Quote a field the way spreadsheets expect when it contains a tab or line
// break (or starts with a quote), so pasted rows keep their shape. Other
// values, JSON included, are copied as they are.
function tsvField(value: unknown): string {
  const s = formatValue(value);
  return /[\t\n\r]/.test(s) || s.startsWith('"') ? `"${s.replace(/"/g, '""')}"` : s;
}

/** Tab-separated rows (pastes into Excel, Sheets and Numbers as cells). */
export function rowsToTsv(rows: Row[], columns: string[], withHeader = false): string {
  const lines = rows.map((r) => columns.map((c) => tsvField(r[c])).join('\t'));
  if (withHeader) lines.unshift(columns.map(tsvField).join('\t'));
  return lines.join('\n');
}

/** One JSON object for a single row, an array for several; columns in result order. */
export function rowsToJson(rows: Row[], columns: string[]): string {
  const objects = rows.map((r) => Object.fromEntries(columns.map((c) => [c, r[c] === undefined ? null : r[c]])));
  return JSON.stringify(objects.length === 1 ? objects[0] : objects, null, 2);
}

/** The values of one column, one per line. */
export function columnToText(rows: Row[], column: string): string {
  return rows.map((r) => formatValue(r[column])).join('\n');
}

/**
 * The row selection after clicking row `index`: a plain click selects only
 * that row, Shift extends from the anchor, Cmd/Ctrl toggles the row.
 */
export function clickRowSelection(
  selected: ReadonlySet<number>,
  anchor: number | null,
  index: number,
  mods: { shift: boolean; toggle: boolean }
): { selected: Set<number>; anchor: number } {
  if (mods.shift && anchor !== null) {
    const next = mods.toggle ? new Set(selected) : new Set<number>();
    const [from, to] = anchor <= index ? [anchor, index] : [index, anchor];
    for (let i = from; i <= to; i++) next.add(i);
    return { selected: next, anchor };
  }
  if (mods.toggle) {
    const next = new Set(selected);
    if (next.has(index)) next.delete(index);
    else next.add(index);
    return { selected: next, anchor: index };
  }
  return { selected: new Set([index]), anchor: index };
}

/** Write text to the clipboard, falling back to a hidden textarea where the API is blocked. */
export async function copyText(text: string): Promise<boolean> {
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // fall through
  }
  const ta = document.createElement('textarea');
  ta.value = text;
  ta.setAttribute('readonly', '');
  ta.style.position = 'fixed';
  ta.style.opacity = '0';
  document.body.appendChild(ta);
  const active = document.activeElement as HTMLElement | null;
  ta.select();
  let ok: boolean;
  try {
    ok = document.execCommand('copy');
  } catch {
    ok = false;
  }
  document.body.removeChild(ta);
  active?.focus?.();
  return ok;
}
