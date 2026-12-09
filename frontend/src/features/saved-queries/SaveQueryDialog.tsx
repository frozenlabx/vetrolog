import { useEffect, useMemo, useRef, useState } from 'react';
import { Bookmark, Loader2, X } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { useSavedQueriesStore } from '@/stores/useSavedQueriesStore';

interface SaveQueryDialogProps {
  isOpen: boolean;
  onClose: () => void;
  query: string;
  defaultName: string;
  onSaved?: (name: string) => void;
}

/** Name a query and keep it in Saved Queries. Saving an existing name in the same folder replaces it. */
export function SaveQueryDialog({ isOpen, onClose, query, defaultName, onSaved }: SaveQueryDialogProps) {
  const queries = useSavedQueriesStore((s) => s.queries);
  const loaded = useSavedQueriesStore((s) => s.loaded);
  const load = useSavedQueriesStore((s) => s.load);
  const save = useSavedQueriesStore((s) => s.save);

  const [name, setName] = useState(defaultName);
  const [folder, setFolder] = useState('');
  const [description, setDescription] = useState('');
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const nameRef = useRef<HTMLInputElement>(null);

  useEffect(() => {
    if (!isOpen) return;
    setName(defaultName);
    setFolder('');
    setDescription('');
    setError(null);
    if (!loaded) void load();
    setTimeout(() => nameRef.current?.select(), 0);
  }, [isOpen, defaultName, loaded, load]);

  const folders = useMemo(
    () => [...new Set(queries.map((q) => q.folder).filter(Boolean))].sort((a, b) => a.localeCompare(b)),
    [queries]
  );
  const existing = useMemo(() => {
    const n = name.trim().toLowerCase();
    const f = folder.trim().replace(/^\/+|\/+$/g, '').toLowerCase();
    return queries.find((q) => q.name.toLowerCase() === n && q.folder.toLowerCase() === f);
  }, [queries, name, folder]);

  if (!isOpen) return null;

  const submit = async () => {
    if (saving) return;
    setSaving(true);
    setError(null);
    try {
      const saved = await save({
        id: existing?.id,
        name,
        folder,
        description: description || existing?.description || '',
        query,
      });
      onSaved?.(saved.name);
      onClose();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 backdrop-blur-xs p-4"
      onMouseDown={(e) => e.target === e.currentTarget && onClose()}
    >
      <form
        role="dialog"
        aria-label="Save query"
        onSubmit={(e) => {
          e.preventDefault();
          void submit();
        }}
        onKeyDown={(e) => e.key === 'Escape' && onClose()}
        className="w-full max-w-md rounded-xl border border-border bg-card shadow-2xl text-foreground"
      >
        <div className="flex items-center justify-between px-5 py-3.5 border-b border-border/70">
          <div className="flex items-center gap-2 text-sm font-semibold">
            <Bookmark className="size-4 text-primary" />
            Save query
          </div>
          <button type="button" onClick={onClose} className="text-muted-foreground hover:text-foreground" aria-label="Close">
            <X className="size-4" />
          </button>
        </div>

        <div className="p-5 space-y-3.5 text-xs">
          <label className="block space-y-1.5">
            <span className="text-muted-foreground">Name</span>
            <Input ref={nameRef} value={name} onChange={(e) => setName(e.target.value)} maxLength={200} autoFocus />
          </label>
          <label className="block space-y-1.5">
            <span className="text-muted-foreground">Folder (optional)</span>
            <Input
              value={folder}
              onChange={(e) => setFolder(e.target.value)}
              list="vetrolog-saved-query-folders"
              placeholder="e.g. reports"
              maxLength={100}
            />
            <datalist id="vetrolog-saved-query-folders">
              {folders.map((f) => (
                <option key={f} value={f} />
              ))}
            </datalist>
          </label>
          <label className="block space-y-1.5">
            <span className="text-muted-foreground">Description (optional)</span>
            <Input
              value={description}
              onChange={(e) => setDescription(e.target.value)}
              placeholder={existing?.description || 'What does this query answer?'}
              maxLength={2000}
            />
          </label>
          <pre className="max-h-28 overflow-auto rounded-md border border-border/60 bg-muted/30 p-2 font-mono text-[11px] text-muted-foreground whitespace-pre-wrap">
            {query.trim() || '(empty query)'}
          </pre>
          {existing && (
            <p className="text-amber-500">
              A saved query with this name already exists{existing.folder ? ` in “${existing.folder}”` : ''}. Saving
              replaces it.
            </p>
          )}
          {error && (
            <p role="alert" className="text-red-400">
              {error}
            </p>
          )}
        </div>

        <div className="flex justify-end gap-2 px-5 py-3 border-t border-border/70 bg-muted/20">
          <Button type="button" variant="ghost" size="sm" onClick={onClose} className="h-8 text-xs">
            Cancel
          </Button>
          <Button type="submit" size="sm" disabled={saving || !name.trim() || !query.trim()} className="h-8 text-xs gap-1.5">
            {saving && <Loader2 className="size-3 animate-spin" />}
            {existing ? 'Replace' : 'Save'}
          </Button>
        </div>
      </form>
    </div>
  );
}
