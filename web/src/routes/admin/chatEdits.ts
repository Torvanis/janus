/**
 * What a tab of Administration → Chat changed, kept apart from the saved
 * settings. The tab shows the saved settings with its changes on top, so
 * whatever is saved elsewhere shows up without touching what was typed here.
 * A save sends the changes only, each with what it replaces, and Janus refuses
 * it when somebody else changed the same thing meanwhile.
 */
import { useCallback, useEffect, useRef, useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { api, ApiError } from '../../lib/api';
import { useToast } from '../../components/ui';
import { CHAT_ADMIN_KEY, CHAT_ADMIN_URL, type ChatAdminDoc, type ChatWebPages } from './ChatAdmin';

/** The same setting, whatever the order of its fields; a field that is not there equals an undefined one. */
export function same(a: unknown, b: unknown): boolean {
  if (a === b) return true;
  if (typeof a !== 'object' || typeof b !== 'object' || a === null || b === null) return false;
  if (Array.isArray(a) !== Array.isArray(b)) return false;
  const x = a as Record<string, unknown>;
  const y = b as Record<string, unknown>;
  if (Array.isArray(a) && a.length !== (b as unknown[]).length) return false;
  return [...new Set([...Object.keys(x), ...Object.keys(y)])].every((k) => same(x[k], y[k]));
}

interface Edit {
  value: unknown;
  /** What was saved when the edit began. */
  was: unknown;
}

export interface Edits<T> {
  /** The saved settings with the changes made here. */
  draft: T;
  set: <K extends keyof T>(key: K, value: T[K]) => void;
  dirty: boolean;
  /** The changed fields, and what each was before. */
  changes: Partial<T>;
  base: Partial<T>;
  discard: () => void;
  /** Call with what was saved: it goes from the changes once the saved settings have come back. */
  settle: (sent: object | undefined) => void;
  /** Somebody else changed the same thing; these are the settings now. The changes stay. */
  rebase: (now: T) => void;
  /** The last save was refused for that reason. */
  conflict: boolean;
}

/** `version` is a value that is another one whenever the settings were read again. */
export function useEdits<T extends object>(saved: T, version: unknown): Edits<T> {
  const [edits, setEdits] = useState<Record<string, Edit>>({});
  const [conflict, setConflict] = useState(false);
  const now = saved as Record<string, unknown>;
  const changed = Object.entries(edits).filter(([k, e]) => !same(e.value, now[k]));
  const pick = (what: (e: Edit) => unknown) => Object.fromEntries(changed.map(([k, e]) => [k, what(e)])) as Partial<T>;

  const latest = useRef(now);
  latest.current = now;
  const settled = useRef<Record<string, unknown> | null>(null);
  useEffect(() => {
    const sent = settled.current;
    if (!sent) return;
    settled.current = null;
    // What was changed again while the save was under way stays.
    setEdits((all) =>
      Object.fromEntries(
        Object.entries(all).flatMap(([k, e]) =>
          !(k in sent) ? [[k, e]] : same(e.value, sent[k]) ? [] : [[k, { ...e, was: latest.current[k] }]],
        ),
      ),
    );
  }, [version]);

  return {
    draft: { ...saved, ...Object.fromEntries(Object.entries(edits).map(([k, e]) => [k, e.value])) },
    set: (key, value) =>
      setEdits((all) => {
        const { [key as string]: old, ...rest } = all;
        const was = old ? old.was : now[key as string];
        return same(value, was) && same(was, now[key as string]) ? rest : { ...rest, [key]: { value, was } };
      }),
    dirty: changed.length > 0,
    changes: pick((e) => e.value),
    base: pick((e) => e.was ?? null),
    discard: () => {
      setEdits({});
      setConflict(false);
    },
    settle: (sent) => {
      settled.current = { ...sent };
      setConflict(false);
    },
    rebase: (next) => {
      setEdits((all) =>
        Object.fromEntries(Object.entries(all).map(([k, e]) => [k, { ...e, was: (next as Record<string, unknown>)[k] }])),
      );
      setConflict(true);
    },
    conflict,
  };
}

/** What a save sends: the changes, and what they replace. */
export type ChatAdminPatch = Partial<Omit<ChatAdminDoc, 'web_pages'>> & {
  web_pages?: Partial<ChatWebPages>;
  base?: Record<string, unknown>;
};

export function useSaveChat({
  saved,
  conflict,
}: {
  saved: (sent: ChatAdminPatch) => void;
  conflict: (now: ChatAdminDoc) => void;
}) {
  const queryClient = useQueryClient();
  const toast = useToast();
  return useMutation({
    mutationFn: (patch: ChatAdminPatch) => api.put<ChatAdminDoc>(CHAT_ADMIN_URL, patch),
    onSuccess: (now, sent) => {
      saved(sent);
      queryClient.setQueryData<ChatAdminDoc>(CHAT_ADMIN_KEY, (old) => (old ? { ...old, ...now } : now));
      void queryClient.invalidateQueries({ queryKey: ['chat'] });
      void queryClient.invalidateQueries({ queryKey: ['me'] });
      toast('Chat settings saved.');
    },
    onError: async (error: Error) => {
      if (error instanceof ApiError && error.status === 409) {
        const now = await queryClient
          .fetchQuery({ queryKey: CHAT_ADMIN_KEY, queryFn: () => api.get<ChatAdminDoc>(CHAT_ADMIN_URL), staleTime: 0 })
          .catch(() => null);
        if (now) conflict(now);
      }
      toast(error.message, 'danger');
    },
  });
}

/** Tells the page whether a tab has unsaved changes. */
export function useReportDirty(dirty: boolean, onDirty: (dirty: boolean) => void): void {
  const report = useRef(onDirty);
  report.current = onDirty;
  useEffect(() => report.current(dirty), [dirty]);
}

/** Which tabs have unsaved changes. */
export function useDirtyTabs(): [boolean, (tab: string) => (dirty: boolean) => void] {
  const [tabs, setTabs] = useState<Record<string, boolean>>({});
  const report = useCallback((tab: string) => (dirty: boolean) => setTabs((all) => ({ ...all, [tab]: dirty })), []);
  return [Object.values(tabs).some(Boolean), report];
}
