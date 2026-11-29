/**
 * One searchable chip picker per filter. Users and models search the server
 * as you type (their lists are long); other fields search the listed
 * choices, and also the server when the list was cut short.
 */
import { useCallback } from 'react';
import { api } from '../../lib/api';
import type { ReportOptions } from '../../lib/reports';
import { LookupInput, type LookupOption } from '../LookupInput';
import './builder.css';

const ROOT = '/api/v1/reports';
/** Fields whose choices always come from a server search. */
export const TYPEAHEAD_DIMENSIONS = new Set(['user', 'model', 'requested_model']);
/** Choices shown per search. */
export const FILTER_SEARCH_LIMIT = 50;
export const FILTER_SEARCH_DEBOUNCE_MS = 300;

export function FilterPicker({
  id,
  label,
  options,
  scope,
  teamId,
  values,
  onChange,
  inputLabel,
}: {
  id: string;
  label: string;
  /** Accessible name of the input; defaults to "Filter <label>". */
  inputLabel?: string;
  options: ReportOptions;
  scope: string;
  teamId: string;
  values: string[];
  onChange: (next: string[]) => void;
}) {
  const listed = options.dimensions[id];
  const remote = TYPEAHEAD_DIMENSIONS.has(id) || !!options.truncated?.[id];
  const search = useCallback(
    async (query: string): Promise<LookupOption[]> => {
      const q = query.trim().toLowerCase();
      const base = listed ?? [];
      const local = base.filter((o) => !q || o.label.toLowerCase().includes(q) || o.id.toLowerCase().includes(q));
      if (!remote || !q) return local.slice(0, FILTER_SEARCH_LIMIT);
      const found = await api.get<ReportOptions>(
        `${ROOT}/options?${new URLSearchParams({
          scope,
          ...(teamId ? { team_id: teamId } : {}),
          dim: id,
          q: query.trim(),
          limit: String(FILTER_SEARCH_LIMIT),
        })}`,
      );
      const more = found?.dimensions?.[id] ?? [];
      return [...more, ...local.filter((o) => !more.some((m) => m.id === o.id))].slice(0, FILTER_SEARCH_LIMIT);
    },
    [listed, remote, scope, teamId, id],
  );
  const resolve = useCallback(
    async (ids: string[]): Promise<LookupOption[]> =>
      ids.map((v) => listed?.find((o) => o.id === v) ?? { id: v, label: v || '(none)' }),
    [listed],
  );
  const unavailable = options.unavailable?.includes(id);
  return (
    <div className="report-filter">
      <span className="field-label" aria-hidden="true">
        {label}
      </span>
      <LookupInput
        label={inputLabel ?? `Filter ${label}`}
        value={values}
        onChange={onChange}
        search={search}
        resolve={resolve}
        placeholder={remote ? `Type to search ${label.toLowerCase()}` : `All ${label.toLowerCase()}`}
        debounceMs={remote ? FILTER_SEARCH_DEBOUNCE_MS : 0}
      />
      {unavailable ? (
        <p className="field-hint">Choices can’t be listed right now. Some choices may be missing.</p>
      ) : (
        options.sampled?.[id] && <p className="field-hint">Some choices may be missing.</p>
      )}
    </div>
  );
}
