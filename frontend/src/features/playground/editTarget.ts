import type { ExtendedSchemaResult } from '@/types/database';

/**
 * Where an inline edit in a query result is written. A result is editable only
 * when every row maps to exactly one row of one table: a plain single-table
 * SELECT of `*` or bare column names, from a table with a primary key whose
 * columns are all in the result. Anything else (joins, aliases, expressions,
 * aggregates, DISTINCT, tables without a key) is read-only, because a guessed
 * key could write to rows the user never saw.
 */
export type EditTarget =
  | {
      editable: true;
      table: string;
      /** Primary-key columns as [table column, result column]. */
      keyColumns: Array<{ table: string; result: string }>;
      /** Result column name → table column name, for editable columns. */
      columnMap: Record<string, string>;
    }
  | { editable: false; reason: string };

const IDENT = String.raw`(?:"((?:[^"]|"")+)"|\x60([^\x60]+)\x60|\[([^\]]+)\]|([A-Za-z_][\w$]*))`;
const SELECT_RE = new RegExp(
  String.raw`^SELECT\s+([\s\S]+?)\s+FROM\s+${IDENT}(?:\s+(WHERE|ORDER\s+BY|LIMIT)\b([\s\S]*))?$`,
  'i'
);
const LIST_ITEM_RE = new RegExp(String.raw`^${IDENT}$`);
const DISALLOWED_TAIL = /\b(JOIN|UNION|INTERSECT|EXCEPT|GROUP\s+BY|HAVING|WINDOW)\b/i;

function identName(m: RegExpMatchArray, offset: number): string {
  if (m[offset] !== undefined) return m[offset].replace(/""/g, '"');
  return m[offset + 1] ?? m[offset + 2] ?? m[offset + 3] ?? '';
}

function stripComments(sql: string): string {
  return sql.replace(/\/\*[\s\S]*?\*\//g, ' ').replace(/--[^\n]*/g, ' ');
}

export function resolveEditTarget(
  query: string | undefined,
  resultColumns: string[],
  schema: ExtendedSchemaResult | null
): EditTarget {
  const sql = stripComments(query || '').trim().replace(/;\s*$/, '').trim();
  const m = sql.match(SELECT_RE);
  if (!m || /;/.test(sql)) {
    return { editable: false, reason: 'Only a plain single-table SELECT can be edited.' };
  }

  const list = m[1].trim();
  const tableName = identName(m, 2);
  const tail = m[7] ?? '';
  if (DISALLOWED_TAIL.test(tail)) {
    return { editable: false, reason: 'Joined, grouped or combined results are read-only.' };
  }

  const selectsAll = list === '*';
  if (!selectsAll) {
    for (const item of list.split(',')) {
      if (!LIST_ITEM_RE.test(item.trim())) {
        return {
          editable: false,
          reason: 'Results with expressions, aliases or DISTINCT are read-only. Select plain columns or *.',
        };
      }
    }
  }

  const table = schema?.tables.find(
    (t) => (t.name || t.tableName || '').toLowerCase() === tableName.toLowerCase()
  );
  if (!table) {
    return { editable: false, reason: `Table "${tableName}" was not found in the schema.` };
  }
  if (table.type && table.type.toLowerCase() === 'view') {
    return { editable: false, reason: `"${tableName}" is a view; views are read-only.` };
  }

  const keyNames =
    table.primaryKeys && table.primaryKeys.length > 0
      ? table.primaryKeys
      : table.columns.filter((c) => c.isPrimaryKey).map((c) => c.name);
  if (keyNames.length === 0) {
    return { editable: false, reason: `"${table.name}" has no primary key, so its rows cannot be edited safely.` };
  }

  // SQLite column names are case-insensitive; map result names onto table names.
  const tableColByLower = new Map(table.columns.map((c) => [c.name.toLowerCase(), c.name]));
  const columnMap: Record<string, string> = {};
  for (const rc of resultColumns) {
    const tc = tableColByLower.get(rc.toLowerCase());
    if (tc && !(rc in columnMap)) columnMap[rc] = tc;
  }
  if (new Set(Object.values(columnMap)).size !== Object.keys(columnMap).length) {
    return { editable: false, reason: 'A column appears more than once in the result.' };
  }

  const keyColumns: Array<{ table: string; result: string }> = [];
  for (const k of keyNames) {
    const rc = resultColumns.find((c) => columnMap[c] === k);
    if (!rc) {
      return {
        editable: false,
        reason: `Include the primary key (${keyNames.join(', ')}) in the SELECT to edit rows.`,
      };
    }
    keyColumns.push({ table: k, result: rc });
  }

  return { editable: true, table: table.name, keyColumns, columnMap };
}
