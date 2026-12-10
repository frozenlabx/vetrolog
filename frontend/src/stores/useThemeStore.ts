import { create } from 'zustand';
import { createPrefSync } from './prefSync';

export type ThemeMode = 'light' | 'dark' | 'system';

interface ThemeState {
  theme: ThemeMode;
  resolvedTheme: 'light' | 'dark';
  /** persist: false applies a theme chosen by the host (VS Code) without saving it. */
  setTheme: (theme: ThemeMode, opts?: { persist?: boolean }) => void;
  toggleTheme: () => void;
  initTheme: () => () => void;
}

const STORAGE_KEY = 'vetrolog_theme';

function getSystemTheme(): 'light' | 'dark' {
  if (typeof window === 'undefined') return 'dark';
  return window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light';
}

function resolveEffectiveTheme(theme: ThemeMode): 'light' | 'dark' {
  if (theme === 'system') {
    return getSystemTheme();
  }
  return theme;
}

function applyThemeToDOM(resolved: 'light' | 'dark') {
  if (typeof document === 'undefined') return;
  const root = document.documentElement;
  if (resolved === 'dark') {
    root.classList.add('dark');
    root.classList.remove('light');
  } else {
    root.classList.remove('dark');
    root.classList.add('light');
  }
  root.style.colorScheme = resolved;
}

const isThemeMode = (v: unknown): v is ThemeMode => v === 'light' || v === 'dark' || v === 'system';

function readLocalTheme(): ThemeMode | null {
  try {
    const saved = localStorage.getItem(STORAGE_KEY);
    return isThemeMode(saved) ? saved : null;
  } catch {
    return null; // localStorage inaccessible
  }
}

function getInitialTheme(): ThemeMode {
  if (typeof window === 'undefined') return 'system';
  return readLocalTheme() ?? 'system';
}

// Appearance is shared by the desktop app and VS Code through the local
// database; the browser copy lets the first paint use the right theme.
const appearancePref = createPrefSync<{ theme: ThemeMode }>({
  key: 'settings.appearance',
  localKey: STORAGE_KEY,
  readLocal: () => {
    const theme = readLocalTheme();
    return theme ? { theme } : null;
  },
  writeLocal: (v) => localStorage.setItem(STORAGE_KEY, v.theme),
  parse: (raw) => {
    const theme = (raw as { theme?: unknown } | null)?.theme;
    return isThemeMode(theme) ? { theme } : null;
  },
  keepLocalCopy: true,
});

const initialMode = getInitialTheme();
const initialResolved = resolveEffectiveTheme(initialMode);
// Apply immediately during module evaluation
applyThemeToDOM(initialResolved);
appearancePref.prime({ theme: initialMode });

export const useThemeStore = create<ThemeState>((set, get) => ({
  theme: initialMode,
  resolvedTheme: initialResolved,

  setTheme: (newTheme: ThemeMode, opts) => {
    if (opts?.persist === false) appearancePref.markTouched();
    else appearancePref.save({ theme: newTheme });
    const resolved = resolveEffectiveTheme(newTheme);
    applyThemeToDOM(resolved);
    set({ theme: newTheme, resolvedTheme: resolved });
  },

  toggleTheme: () => {
    const currentResolved = get().resolvedTheme;
    const nextTheme: ThemeMode = currentResolved === 'dark' ? 'light' : 'dark';
    get().setTheme(nextTheme);
  },

  initTheme: () => {
    if (typeof window === 'undefined') return () => {};

    // Initial sync
    const currentMode = get().theme;
    const resolved = resolveEffectiveTheme(currentMode);
    applyThemeToDOM(resolved);
    set({ resolvedTheme: resolved });

    // Listen to OS color scheme changes
    const mediaQuery = window.matchMedia('(prefers-color-scheme: dark)');
    const handleChange = (e: MediaQueryListEvent) => {
      const mode = get().theme;
      if (mode === 'system') {
        const nextResolved = e.matches ? 'dark' : 'light';
        applyThemeToDOM(nextResolved);
        set({ resolvedTheme: nextResolved });
      }
    };

    mediaQuery.addEventListener('change', handleChange);
    return () => mediaQuery.removeEventListener('change', handleChange);
  },
}));


const applyStoredTheme = ({ theme }: { theme: ThemeMode }) => {
  const resolved = resolveEffectiveTheme(theme);
  applyThemeToDOM(resolved);
  useThemeStore.setState({ theme, resolvedTheme: resolved });
};

/** Loads the saved theme from the local database. Call once at startup. */
export function hydrateThemePref(): Promise<void> {
  return appearancePref.hydrate(applyStoredTheme);
}

/** Applies a theme another device synced into the local database. */
export function reloadThemePref(): Promise<void> {
  return appearancePref.reload(applyStoredTheme);
}
