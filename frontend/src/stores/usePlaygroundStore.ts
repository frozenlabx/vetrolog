import { create } from 'zustand';
import {
  ExtendedSchemaResult,
  QueryPlanResult,
  SimulationResult,
  AIConfig,
} from '@/types/database';
import { apiBridge, isWailsApp } from '@/services/apiBridge';
import { formatSqlIdentifier } from '@/features/playground/services/sqlIdentifier';
import { useAdbStore } from './useAdbStore';
import { useDatabaseStore } from './useDatabaseStore';
import { useConnectionManagerStore } from './useConnectionManagerStore';
import { telemetry } from '@/features/telemetry/telemetryService';
import { createPrefSync } from './prefSync';

export type PlaygroundTab = 'results' | 'plan' | 'profiler' | 'advisor' | 'history' | 'saved';
export type WorkspaceView = 'grid' | 'playground' | 'diagram';

export interface HistoryItem {
  id: string;
  query: string;
  durationMs: number;
  timestamp: number;
  success: boolean;
  rowsCount: number;
  error?: string;
}

export interface QueryResultData {
  requestId: string;
  databaseId: string;
  query: string;
  columns: { name: string; type: string }[];
  rows: Record<string, unknown>[];
  affected: number;
  durationMs: number;
  success: boolean;
  error?: string;
  defaultLimitApplied?: boolean;
}

export interface QueryTab {
  id: string;
  title: string;
  query: string;
  createdAt: number;
  databaseId?: string;
  isExecuting?: boolean;
  result?: QueryResultData | null;
  queryPlan?: QueryPlanResult | null;
  filterText?: string;
  sortCol?: string | null;
  sortAsc?: boolean;
  currentPage?: number;
  pageSize?: number;
}

interface PlaygroundState {
  // Navigation & Workspace
  activeWorkspaceView: WorkspaceView;
  setActiveWorkspaceView: (view: WorkspaceView) => void;

  // Tabs State
  tabs: QueryTab[];
  activeTabId: string;
  addTab: (initialQuery?: string, title?: string, databaseId?: string) => string;
  closeTab: (tabId: string) => void;
  closeOtherTabs: (tabId: string) => void;
  closeTabsToTheRight: (tabId: string) => void;
  duplicateTab: (tabId: string) => string;
  renameTab: (tabId: string, newTitle: string) => void;
  setActiveTabId: (tabId: string) => void;
  updateActiveTabState: (updates: Partial<QueryTab>) => void;
  openTableInPlayground: (tableName: string) => Promise<void>;

  // Editor (bound to activeTab)
  query: string;
  setQuery: (query: string) => void;
  activeTab: PlaygroundTab;
  setActiveTab: (tab: PlaygroundTab) => void;

  // Operations State
  isExecuting: boolean;
  isExplaining: boolean;
  isSimulating: boolean;
  queryPlan: QueryPlanResult | null;
  simulation: SimulationResult | null;
  extendedSchema: ExtendedSchemaResult | null;
  isLoadingSchema: boolean;

  // Profiler Metrics
  profilerHistory: number[];
  lastSelectivity: number | null;

  // History & Bookmarks
  executionHistory: HistoryItem[];

  // AI BYOK Settings
  aiConfig: AIConfig;
  isAiSettingsOpen: boolean;
  setIsAiSettingsOpen: (open: boolean) => void;
  setAiConfig: (config: Partial<AIConfig>) => void;

  // Actions
  loadExtendedSchema: () => Promise<void>;
  runExecute: (overrideSql?: string) => Promise<void>;
  cancelExecution: () => void;
  formatSql: () => void;
  runExplain: (overrideSql?: string) => Promise<void>;
  runDryRun: (overrideSql?: string) => Promise<void>;
  /** Creates the index on the device database. Throws with the reason on failure. */
  applyIndex: (indexSql: string) => Promise<void>;
  /** Writes one cell of a query result back to its device table. Throws with the reason on failure. */
  updateResultCell: (edit: ResultCellEdit) => Promise<void>;
}

export interface ResultCellEdit {
  /** Table the result rows come from. */
  table: string;
  /** Primary key of the edited row, by table column name. */
  key: Record<string, unknown>;
  /** The same key by result column name, used to patch the displayed rows. */
  resultKey: Record<string, unknown>;
  /** Table column and result column being edited. */
  column: string;
  resultColumn: string;
  value: unknown;
}

/**
 * The selected device database, for writes. Throws if the playground is on a
 * remote connection (these writes go only to device databases) or nothing is
 * selected.
 */
function currentDeviceTarget(): { deviceId: string; packageName: string; remotePath: string } {
  if (useConnectionManagerStore.getState().workspaceMode === 'remote') {
    throw new Error('Inline editing is only available for device databases. Use an UPDATE statement instead.');
  }
  const deviceId = useAdbStore.getState().selectedDeviceId;
  const packageName = useAdbStore.getState().selectedPackageName;
  const selectedDbId = useDatabaseStore.getState().selectedDatabaseId;
  const currentDb = useDatabaseStore.getState().databases.find((d) => d.id === selectedDbId);
  const remotePath = currentDb?.path || useAdbStore.getState().selectedDbRemotePath;
  if (!deviceId || !packageName || !remotePath) {
    throw new Error('No device database is selected.');
  }
  return { deviceId, packageName, remotePath };
}

const DEFAULT_AI_CONFIG: AIConfig = {
  provider: 'offline',
  modelName: 'gemini-2.5-flash',
  ollamaBaseUrl: 'http://localhost:11434',
};

const TABS_STORAGE_KEY = 'vetrolog_query_tabs';
const DEFAULT_INITIAL_QUERY = "SELECT * FROM sqlite_master WHERE type = 'table';";

const AI_CONFIG_KEY = 'vetrolog_ai_config';

function parseAiConfig(raw: unknown): AIConfig | null {
  if (!raw || typeof raw !== 'object') return null;
  const parsed = { ...(raw as Partial<AIConfig>) };
  if (parsed.modelName === 'gemini-1.5-flash') {
    parsed.modelName = 'gemini-2.5-flash';
  }
  return { ...DEFAULT_AI_CONFIG, ...parsed };
}

function readLocalAiConfig(): AIConfig | null {
  try {
    const raw = localStorage.getItem(AI_CONFIG_KEY);
    return raw ? parseAiConfig(JSON.parse(raw)) : null;
  } catch {
    return null;
  }
}

function loadStoredAiConfig(): AIConfig {
  return readLocalAiConfig() ?? DEFAULT_AI_CONFIG;
}

// AI settings hold API keys: once the local database has them, they are
// removed from browser storage.
const aiConfigPref = createPrefSync<AIConfig>({
  key: 'settings.ai',
  localKey: AI_CONFIG_KEY,
  readLocal: readLocalAiConfig,
  writeLocal: (v) => localStorage.setItem(AI_CONFIG_KEY, JSON.stringify(v)),
  parse: parseAiConfig,
  keepLocalCopy: false,
});

interface StoredTabs {
  tabs: QueryTab[];
  activeTabId: string;
}

function parseStoredTabs(parsed: unknown): StoredTabs | null {
  const doc = parsed as { tabs?: unknown; activeTabId?: unknown } | null;
  if (!doc || !Array.isArray(doc.tabs) || doc.tabs.length === 0) return null;
  const tabs: QueryTab[] = doc.tabs.map((t: any, idx: number) => ({
    id: t.id || `tab_${Date.now()}_${idx}`,
    title: t.title || `Query ${idx + 1}`,
    query: typeof t.query === 'string' ? t.query : DEFAULT_INITIAL_QUERY,
    createdAt: t.createdAt || Date.now(),
    databaseId: t.databaseId || undefined,
    result: null,
    queryPlan: null,
    filterText: '',
    sortCol: null,
    sortAsc: true,
    currentPage: 1,
    pageSize: 50,
  }));
  const activeTabId = tabs.some((t) => t.id === doc.activeTabId)
    ? (doc.activeTabId as string)
    : tabs[0].id;
  return { tabs, activeTabId };
}

function readLocalTabs(): StoredTabs | null {
  try {
    const raw = localStorage.getItem(TABS_STORAGE_KEY);
    return raw ? parseStoredTabs(JSON.parse(raw)) : null;
  } catch {
    return null;
  }
}

function loadStoredTabs(): StoredTabs {
  const stored = readLocalTabs();
  if (stored) return stored;

  const defaultTab: QueryTab = {
    id: `tab_${Date.now()}`,
    title: 'Query 1',
    query: DEFAULT_INITIAL_QUERY,
    createdAt: Date.now(),
    filterText: '',
    sortCol: null,
    sortAsc: true,
    currentPage: 1,
    pageSize: 50,
  };
  return { tabs: [defaultTab], activeTabId: defaultTab.id };
}

/** Only what is worth keeping: results and plans are not saved. */
function serializeTabs(tabs: QueryTab[], activeTabId: string) {
  return {
    tabs: tabs.map((t) => ({
      id: t.id,
      title: t.title,
      query: t.query,
      createdAt: t.createdAt,
      databaseId: t.databaseId,
    })),
    activeTabId,
  };
}

// Open tabs are kept per app: the desktop app and VS Code each have their own.
const tabsPref = createPrefSync<StoredTabs>({
  key: () => (isWailsApp() ? 'workspace.desktop' : 'workspace.web'),
  localKey: TABS_STORAGE_KEY,
  readLocal: readLocalTabs,
  writeLocal: (v) => localStorage.setItem(TABS_STORAGE_KEY, JSON.stringify(serializeTabs(v.tabs, v.activeTabId))),
  parse: parseStoredTabs,
  keepLocalCopy: true,
});

function saveTabsToStorage(tabs: QueryTab[], activeTabId: string) {
  const doc = serializeTabs(tabs, activeTabId);
  tabsPref.save(doc as StoredTabs);
}

function formatSqlQuery(sql: string): string {
  if (!sql.trim()) return sql;
  const keywords = [
    'SELECT', 'DISTINCT', 'FROM', 'WHERE', 'AND', 'OR', 'NOT',
    'GROUP BY', 'HAVING', 'ORDER BY', 'LIMIT', 'OFFSET',
    'INNER JOIN', 'LEFT JOIN', 'RIGHT JOIN', 'CROSS JOIN', 'JOIN', 'ON',
    'INSERT INTO', 'VALUES', 'UPDATE', 'SET', 'DELETE FROM',
    'CREATE TABLE', 'DROP TABLE', 'ALTER TABLE', 'PRAGMA',
    'ASC', 'DESC', 'NULL', 'IS NOT NULL', 'IS NULL', 'IN', 'LIKE', 'BETWEEN', 'UNION', 'ALL'
  ];

  let formatted = sql.trim();
  keywords.forEach((kw) => {
    const regex = new RegExp(`\\b${kw}\\b`, 'gi');
    formatted = formatted.replace(regex, kw);
  });

  const majorClauses = [
    'FROM', 'WHERE', 'GROUP BY', 'HAVING', 'ORDER BY', 'LIMIT',
    'LEFT JOIN', 'INNER JOIN', 'RIGHT JOIN', 'CROSS JOIN', 'JOIN',
    'SET', 'VALUES'
  ];
  majorClauses.forEach((clause) => {
    const regex = new RegExp(`\\s+(${clause})\\b`, 'g');
    formatted = formatted.replace(regex, '\n$1');
  });

  return formatted;
}

const initialTabsState = loadStoredTabs();
const initialActiveTab = initialTabsState.tabs.find((t) => t.id === initialTabsState.activeTabId) || initialTabsState.tabs[0];
tabsPref.prime(serializeTabs(initialTabsState.tabs, initialTabsState.activeTabId) as StoredTabs);
const initialAiConfig = loadStoredAiConfig();
aiConfigPref.prime(initialAiConfig);

export const usePlaygroundStore = create<PlaygroundState>((set, get) => ({
  activeWorkspaceView: 'grid',
  setActiveWorkspaceView: (view) => set({ activeWorkspaceView: view }),

  tabs: initialTabsState.tabs,
  activeTabId: initialTabsState.activeTabId,

  addTab: (initialQuery, title, databaseId) => {
    const state = get();
    const newId = `tab_${Date.now()}_${Math.random().toString(36).substring(2, 6)}`;
    const nextNumber = state.tabs.length + 1;
    const currentDbId = databaseId || useDatabaseStore.getState().selectedDatabaseId || undefined;
    const newTab: QueryTab = {
      id: newId,
      title: title || `Query ${nextNumber}`,
      query: initialQuery !== undefined ? initialQuery : DEFAULT_INITIAL_QUERY,
      createdAt: Date.now(),
      databaseId: currentDbId,
      filterText: '',
      sortCol: null,
      sortAsc: true,
      currentPage: 1,
      pageSize: 50,
      result: null,
      queryPlan: null,
    };
    const updatedTabs = [...state.tabs, newTab];
    set({
      tabs: updatedTabs,
      activeTabId: newId,
      query: newTab.query,
      queryPlan: null,
    });
    saveTabsToStorage(updatedTabs, newId);
    return newId;
  },

  closeTab: (tabId) => {
    const state = get();
    // If only one tab left, reset it rather than leaving empty workspace
    if (state.tabs.length <= 1) {
      const resetTab: QueryTab = {
        id: `tab_${Date.now()}`,
        title: 'Query 1',
        query: DEFAULT_INITIAL_QUERY,
        createdAt: Date.now(),
        filterText: '',
        sortCol: null,
        sortAsc: true,
        currentPage: 1,
        pageSize: 50,
        result: null,
        queryPlan: null,
      };
      set({
        tabs: [resetTab],
        activeTabId: resetTab.id,
        query: resetTab.query,
        queryPlan: null,
      });
      saveTabsToStorage([resetTab], resetTab.id);
      return;
    }

    const closeIndex = state.tabs.findIndex((t) => t.id === tabId);
    const updatedTabs = state.tabs.filter((t) => t.id !== tabId);

    let nextActiveId = state.activeTabId;
    if (state.activeTabId === tabId) {
      const nextIndex = Math.max(0, closeIndex - 1);
      nextActiveId = updatedTabs[nextIndex]?.id || updatedTabs[0].id;
    }

    const nextTab = updatedTabs.find((t) => t.id === nextActiveId) || updatedTabs[0];
    set({
      tabs: updatedTabs,
      activeTabId: nextActiveId,
      query: nextTab.query,
      queryPlan: nextTab.queryPlan || null,
    });
    saveTabsToStorage(updatedTabs, nextActiveId);
  },

  closeOtherTabs: (tabId) => {
    const state = get();
    const keptTab = state.tabs.find((t) => t.id === tabId) || state.tabs[0];
    const updatedTabs = [keptTab];
    set({
      tabs: updatedTabs,
      activeTabId: keptTab.id,
      query: keptTab.query,
      queryPlan: keptTab.queryPlan || null,
    });
    saveTabsToStorage(updatedTabs, keptTab.id);
  },

  closeTabsToTheRight: (tabId) => {
    const state = get();
    const targetIdx = state.tabs.findIndex((t) => t.id === tabId);
    if (targetIdx === -1) return;

    const updatedTabs = state.tabs.slice(0, targetIdx + 1);
    let nextActiveId = state.activeTabId;
    if (!updatedTabs.some((t) => t.id === nextActiveId)) {
      nextActiveId = tabId;
    }
    const nextTab = updatedTabs.find((t) => t.id === nextActiveId) || updatedTabs[0];
    set({
      tabs: updatedTabs,
      activeTabId: nextActiveId,
      query: nextTab.query,
      queryPlan: nextTab.queryPlan || null,
    });
    saveTabsToStorage(updatedTabs, nextActiveId);
  },

  duplicateTab: (tabId) => {
    const state = get();
    const sourceTab = state.tabs.find((t) => t.id === tabId);
    if (!sourceTab) return state.activeTabId;

    const newId = `tab_${Date.now()}_${Math.random().toString(36).substring(2, 6)}`;
    const newTab: QueryTab = {
      ...sourceTab,
      id: newId,
      title: `${sourceTab.title} (Copy)`,
      createdAt: Date.now(),
    };

    const targetIdx = state.tabs.findIndex((t) => t.id === tabId);
    const updatedTabs = [
      ...state.tabs.slice(0, targetIdx + 1),
      newTab,
      ...state.tabs.slice(targetIdx + 1),
    ];

    set({
      tabs: updatedTabs,
      activeTabId: newId,
      query: newTab.query,
      queryPlan: newTab.queryPlan || null,
    });
    saveTabsToStorage(updatedTabs, newId);
    return newId;
  },

  renameTab: (tabId, newTitle) => {
    const trimmed = newTitle.trim();
    if (!trimmed) return;
    set((state) => {
      const updatedTabs = state.tabs.map((t) =>
        t.id === tabId ? { ...t, title: trimmed } : t
      );
      saveTabsToStorage(updatedTabs, state.activeTabId);
      return { tabs: updatedTabs };
    });
  },

  setActiveTabId: (tabId) => {
    const state = get();
    const targetTab = state.tabs.find((t) => t.id === tabId);
    if (!targetTab) return;

    // If tab has a bound database, sync selectedDatabaseId to it
    if (targetTab.databaseId) {
      const currentSelected = useDatabaseStore.getState().selectedDatabaseId;
      if (currentSelected !== targetTab.databaseId) {
        useDatabaseStore.getState().selectDatabase(targetTab.databaseId);
        const db = useDatabaseStore.getState().databases.find((d) => d.id === targetTab.databaseId);
        if (db?.path) {
          useAdbStore.getState().setSelectedDbRemotePath(db.path);
        }
      }
    }

    set({
      activeTabId: tabId,
      query: targetTab.query,
      queryPlan: targetTab.queryPlan || null,
    });
    saveTabsToStorage(state.tabs, tabId);
    get().loadExtendedSchema();
  },

  updateActiveTabState: (updates) => {
    set((state) => {
      const updatedTabs = state.tabs.map((t) =>
        t.id === state.activeTabId ? { ...t, ...updates } : t
      );
      return { tabs: updatedTabs };
    });
  },

  openTableInPlayground: async (tableName) => {
    const state = get();
    const formattedTable = formatSqlIdentifier(tableName);
    const targetSql = `SELECT * FROM ${formattedTable} LIMIT 50;`;
    const currentDbId = useDatabaseStore.getState().selectedDatabaseId || undefined;

    // 1. Check if a tab is already open for this specific table
    const existingTab = state.tabs.find(
      (t) => t.title.toLowerCase() === tableName.toLowerCase()
    );

    if (existingTab) {
      set({
        activeTabId: existingTab.id,
        query: existingTab.query,
        queryPlan: existingTab.queryPlan || null,
        activeTab: 'results',
      });
      saveTabsToStorage(state.tabs, existingTab.id);
      if (!existingTab.result || !existingTab.result.success) {
        await get().runExecute(existingTab.query);
      }
      return;
    }

    // 2. Check if current active tab is pristine/default and can be repurposed
    const activeTab = state.tabs.find((t) => t.id === state.activeTabId);
    const isPristine =
      activeTab &&
      activeTab.title.startsWith('Query ') &&
      !activeTab.result &&
      (activeTab.query === DEFAULT_INITIAL_QUERY || !activeTab.query.trim());

    if (isPristine) {
      const updatedTabs = state.tabs.map((t) =>
        t.id === activeTab.id
          ? {
              ...t,
              title: tableName,
              query: targetSql,
              databaseId: currentDbId,
            }
          : t
      );
      set({
        tabs: updatedTabs,
        query: targetSql,
        activeTab: 'results',
      });
      saveTabsToStorage(updatedTabs, activeTab.id);
      await get().runExecute(targetSql);
      return;
    }

    // 3. Otherwise, open a new tab for this table
    const newId = `tab_${Date.now()}_${Math.random().toString(36).substring(2, 6)}`;
    const newTab: QueryTab = {
      id: newId,
      title: tableName,
      query: targetSql,
      createdAt: Date.now(),
      databaseId: currentDbId,
      filterText: '',
      sortCol: null,
      sortAsc: true,
      currentPage: 1,
      pageSize: 50,
      result: null,
      queryPlan: null,
    };
    const updatedTabs = [...state.tabs, newTab];
    set({
      tabs: updatedTabs,
      activeTabId: newId,
      query: targetSql,
      queryPlan: null,
      activeTab: 'results',
    });
    saveTabsToStorage(updatedTabs, newId);
    await get().runExecute(targetSql);
  },

  query: initialActiveTab.query,
  setQuery: (query) => {
    set((state) => {
      const updatedTabs = state.tabs.map((t) =>
        t.id === state.activeTabId ? { ...t, query } : t
      );
      saveTabsToStorage(updatedTabs, state.activeTabId);
      return { query, tabs: updatedTabs };
    });
  },

  activeTab: 'results',
  setActiveTab: (activeTab) => {
    set({ activeTab });
    if ((activeTab === 'plan' || activeTab === 'advisor') && get().query.trim()) {
      get().runExplain();
    }
  },

  isExecuting: false,
  isExplaining: false,
  isSimulating: false,
  queryPlan: null,
  simulation: null,
  extendedSchema: null,
  isLoadingSchema: false,

  profilerHistory: [],
  lastSelectivity: null,
  executionHistory: [],

  aiConfig: initialAiConfig,
  isAiSettingsOpen: false,
  setIsAiSettingsOpen: (open) => set({ isAiSettingsOpen: open }),
  setAiConfig: (update) =>
    set((state) => {
      const merged = { ...state.aiConfig, ...update };
      aiConfigPref.save(merged);
      return { aiConfig: merged };
    }),

  cancelExecution: () => {
    set((state) => ({
      isExecuting: false,
      isExplaining: false,
      isSimulating: false,
      tabs: state.tabs.map((t) =>
        t.id === state.activeTabId ? { ...t, isExecuting: false } : t
      ),
    }));
  },

  formatSql: () => {
    const current = get().query;
    get().setQuery(formatSqlQuery(current));
  },

  loadExtendedSchema: async () => {
    const isRemote = useConnectionManagerStore.getState().workspaceMode === 'remote';
    if (isRemote) {
      const activeSession = useConnectionManagerStore.getState().activeSession;
      const remoteTables = useConnectionManagerStore.getState().remoteTables;
      const curTableSchema = useConnectionManagerStore.getState().tableSchema;
      const databases = useDatabaseStore.getState().databases;
      const activeDb = databases[0];

      if (remoteTables && remoteTables.length > 0) {
        const tables = remoteTables.map((t) => {
          if (curTableSchema && curTableSchema.name.toLowerCase() === t.name.toLowerCase()) {
            return curTableSchema;
          }
          const matchDbTable = activeDb?.tables.find(
            (dt) => dt.name.toLowerCase() === t.name.toLowerCase()
          );
          return {
            tableName: t.name,
            name: t.name,
            schema: t.schema || 'public',
            type: t.type || 'table',
            rowCount: t.rowCount || 0,
            columns: (t.columns && t.columns.length > 0 ? t.columns : matchDbTable?.columns || []).map((c: any) => ({
              name: c.name,
              type: c.type || 'TEXT',
              isPrimaryKey: !!c.isPrimaryKey,
              isNullable: !!c.isNullable,
            })),
            primaryKeys: [],
            indexes: [],
            foreignKeys: [],
          };
        });

        set({
          extendedSchema: {
            databaseName: activeSession?.config.database || 'remote',
            tables,
            relations: [],
          } as any,
        });
      }
      return;
    }

    const deviceId = useAdbStore.getState().selectedDeviceId;
    const packageName = useAdbStore.getState().selectedPackageName;
    const selectedDbId = useDatabaseStore.getState().selectedDatabaseId;
    const databases = useDatabaseStore.getState().databases;

    const currentDb = databases.find((d) => d.id === selectedDbId);
    const remotePath = currentDb?.path || useAdbStore.getState().selectedDbRemotePath;

    if (!deviceId || !packageName || !remotePath) return;

    set({ isLoadingSchema: true });
    try {
      const schema = await apiBridge.getExtendedSchema(deviceId, packageName, remotePath);
      set({ extendedSchema: schema });
    } catch {
      // Ignore schema load error
    } finally {
      set({ isLoadingSchema: false });
    }
  },

  runExecute: async (overrideSql) => {
    const sql = overrideSql || get().query;
    if (!sql.trim()) return;

    const targetTabId = get().activeTabId;

    set((state) => ({
      isExecuting: true,
      tabs: state.tabs.map((t) =>
        t.id === targetTabId ? { ...t, isExecuting: true } : t
      ),
    }));

    const startTime = performance.now();

    try {
      const isRemote = useConnectionManagerStore.getState().workspaceMode === 'remote';
      let result: any = null;

      if (isRemote) {
        result = await useConnectionManagerStore.getState().executeRemoteQuery(sql);
      } else {
        result = await useAdbStore.getState().executeQuery(sql);
      }
      const elapsed = performance.now() - startTime;

      if (result) {
        const rowsReturned = result.rows ? result.rows.length : 0;
        const totalRowsEstimate = useDatabaseStore.getState().totalRows || rowsReturned || 1;
        const selectivity = Math.min(100, Math.round((rowsReturned / totalRowsEstimate) * 100));

        const hasExplicitLimit = /\bLIMIT\s+\d+/i.test(sql);
        const isSelectQuery = /^\s*SELECT\b/i.test(sql);
        const defaultLimitApplied = Boolean(result.defaultLimitApplied) || (isSelectQuery && !hasExplicitLimit);

        const tabResult: QueryResultData = {
          requestId: result.requestId || `query_${Date.now()}`,
          databaseId: result.databaseId || useDatabaseStore.getState().selectedDatabaseId || '',
          query: sql,
          columns: (result.columns || []).map((col: any) =>
            typeof col === 'string'
              ? { name: col, type: 'TEXT' }
              : { name: col.name, type: col.type || 'TEXT' }
          ),
          rows: result.rows || [],
          affected: result.affected || 0,
          durationMs: result.durationMs || elapsed,
          success: result.success,
          error: result.error,
          defaultLimitApplied,
        };

        set((state) => ({
          activeTab: 'results',
          lastSelectivity: selectivity,
          profilerHistory: [...state.profilerHistory.slice(-9), result.durationMs || elapsed],
          tabs: state.tabs.map((t) =>
            t.id === targetTabId
              ? {
                  ...t,
                  isExecuting: false,
                  result: tabResult,
                }
              : t
          ),
          executionHistory: [
            {
              id: `run_${Date.now()}`,
              query: sql,
              durationMs: result.durationMs || elapsed,
              timestamp: Date.now(),
              success: result.success,
              rowsCount: rowsReturned,
              error: result.error,
            },
            ...state.executionHistory.slice(0, 49),
          ],
        }));

        // Trigger Explain on demand only if user is actively inspecting Plan or Advisor
        if (get().activeTab === 'plan' || get().activeTab === 'advisor') {
          get().runExplain(sql);
        }

        telemetry.trackFeature('sql_playground_query_executed', {
          success: result.success,
          duration_ms: Math.round(result.durationMs || elapsed),
        });
      }
    } catch (err) {
      console.error('Playground executeQuery error:', err);
    } finally {
      set((state) => ({
        isExecuting: false,
        tabs: state.tabs.map((t) =>
          t.id === targetTabId ? { ...t, isExecuting: false } : t
        ),
      }));
    }
  },

  runExplain: async (overrideSql) => {
    const sql = overrideSql || get().query;
    if (!sql.trim()) return;

    const deviceId = useAdbStore.getState().selectedDeviceId;
    const packageName = useAdbStore.getState().selectedPackageName;
    const selectedDbId = useDatabaseStore.getState().selectedDatabaseId;
    const databases = useDatabaseStore.getState().databases;

    const currentDb = databases.find((d) => d.id === selectedDbId);
    const remotePath = currentDb?.path || useAdbStore.getState().selectedDbRemotePath;

    if (!deviceId || !packageName || !remotePath) return;

    const targetTabId = get().activeTabId;
    set({ isExplaining: true });

    try {
      const plan = await apiBridge.explainQuery(deviceId, packageName, remotePath, sql);
      set((state) => ({
        queryPlan: plan,
        tabs: state.tabs.map((t) =>
          t.id === targetTabId ? { ...t, queryPlan: plan } : t
        ),
      }));

      telemetry.trackFeature('visual_query_plan_viewed', {
        has_full_scan: plan.hasFullScan,
      });
    } catch (e: any) {
      const fallbackPlan: QueryPlanResult = {
        rawNodes: [],
        rootNodes: [],
        hasFullScan: false,
        hasTempBTree: false,
        summary: 'Failed to explain query',
        durationMs: 0,
        success: false,
        error: e.message || 'Explain failed',
      };
      set((state) => ({
        queryPlan: fallbackPlan,
        tabs: state.tabs.map((t) =>
          t.id === targetTabId ? { ...t, queryPlan: fallbackPlan } : t
        ),
      }));
    } finally {
      set({ isExplaining: false });
    }
  },

  runDryRun: async (overrideSql) => {
    const sql = overrideSql || get().query;
    if (!sql.trim()) return;

    const isRemote = useConnectionManagerStore.getState().workspaceMode === 'remote';
    if (isRemote) {
      const activeSession = useConnectionManagerStore.getState().activeSession;
      if (!activeSession) return;

      set({ isSimulating: true });
      try {
        const sim = await useConnectionManagerStore.getState().simulateRemoteQuery(sql);
        set({ simulation: sim });
      } catch (e: any) {
        set({
          simulation: {
            query: sql,
            isMutation: true,
            affectedRows: 0,
            durationMs: 0,
            success: false,
            error: e.message || 'Dry-run simulation failed',
          },
        });
      } finally {
        set({ isSimulating: false });
      }
      return;
    }

    const deviceId = useAdbStore.getState().selectedDeviceId;
    const packageName = useAdbStore.getState().selectedPackageName;
    const selectedDbId = useDatabaseStore.getState().selectedDatabaseId;
    const databases = useDatabaseStore.getState().databases;

    const currentDb = databases.find((d) => d.id === selectedDbId);
    const remotePath = currentDb?.path || useAdbStore.getState().selectedDbRemotePath;

    if (!deviceId || !packageName || !remotePath) return;

    set({ isSimulating: true });
    try {
      const sim = await apiBridge.simulateQuery(deviceId, packageName, remotePath, sql);
      set({ simulation: sim });
    } catch (e: any) {
      set({
        simulation: {
          query: sql,
          isMutation: true,
          affectedRows: 0,
          durationMs: 0,
          success: false,
          error: e.message || 'Dry-run simulation failed',
        },
      });
    } finally {
      set({ isSimulating: false });
    }
  },

  applyIndex: async (indexSql: string) => {
    const { deviceId, packageName, remotePath } = currentDeviceTarget();
    if (!(await apiBridge.createIndex(deviceId, packageName, remotePath, indexSql))) {
      throw new Error('The index was not created.');
    }
    await get().loadExtendedSchema();
    await get().runExplain();
  },

  updateResultCell: async ({ table, key, resultKey, column, resultColumn, value }) => {
    const targetTabId = get().activeTabId;
    const tab = get().tabs.find((t) => t.id === targetTabId);
    const { deviceId, packageName, remotePath } = currentDeviceTarget();
    if (tab?.result?.databaseId && tab.result.databaseId !== useDatabaseStore.getState().selectedDatabaseId) {
      throw new Error('This result came from a different database. Run the query again before editing.');
    }

    if (!(await apiBridge.updateRow(deviceId, packageName, remotePath, table, key, { [column]: value }))) {
      throw new Error('The change was not saved to the device.');
    }

    const matches = (r: Record<string, unknown>) =>
      Object.entries(resultKey).every(([c, v]) => r[c] === v);
    const patch = (rows: Record<string, unknown>[]) =>
      rows.map((r) => (matches(r) ? { ...r, [resultColumn]: value } : r));

    const latest = useDatabaseStore.getState().latestQueryResult;
    if (latest && latest.rows) {
      useDatabaseStore.getState().setLatestQueryResult({ ...latest, rows: patch(latest.rows) });
    }
    set((state) => ({
      tabs: state.tabs.map((t) =>
        t.id === targetTabId && t.result && t.result.rows
          ? { ...t, result: { ...t.result, rows: patch(t.result.rows) } }
          : t
      ),
    }));
  },
}));

/**
 * Loads open tabs and AI settings from the local database (shared with the
 * other VetroLog app on this machine) and moves values that older versions
 * kept in browser storage into it. Call once at startup.
 */
export async function hydratePlaygroundPrefs(): Promise<void> {
  await Promise.all([
    tabsPref.hydrate((stored) => {
      const active = stored.tabs.find((t) => t.id === stored.activeTabId) ?? stored.tabs[0];
      usePlaygroundStore.setState({
        tabs: stored.tabs,
        activeTabId: active.id,
        query: active.query,
        queryPlan: null,
      });
    }),
    aiConfigPref.hydrate((aiConfig) => usePlaygroundStore.setState({ aiConfig })),
  ]);
}
