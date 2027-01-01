import { Collection } from '../../components/Collection';
import { useCallback, useEffect, useRef, useState, type ReactNode } from 'react';
import { Link, useLocation, useNavigate, useParams } from 'react-router-dom';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { api, qs } from '../../lib/api';
import { listAdminModels } from '../../api/client';
import type { Model, Upstream } from '../../lib/types';
import { formatDateTime, formatModelRate, formatRelative, titleCase } from '../../lib/format';
import { AsyncSection, Badge, ConfirmDialog, Drawer, Field, Modal, useToast } from '../../components/ui';
import { IconButton, RowActions } from '../../components/IconButton';
import { Truncate } from '../../components/TableText';
import { RateCardDialog } from './RateCardDialog';
import { useDebounced, useUnsavedGuard, useUrlState } from '../../lib/hooks';
import { t, type MessageKey } from '../../lib/i18n';
import { useLocalOnly } from '../../app/session';
import { SearchInput, SortHeader, useTableSort } from '../shared';
import { availablePresets, presetForUpstream, providerLabel, type ProviderPreset } from './providerPresets';
import { ComfyWorkflows } from './ComfyWorkflows';
import { CustomEngineModels } from './CustomEngineModels';
import {
  BillingConditionsFields,
  conditionDraft,
  conditionErrors,
  conditionsPatch,
  sameConditions,
  type ConditionDraft,
} from './BillingConditionsFields';

interface UpstreamsResponse {
  upstreams: Upstream[];
  adapter_types: string[];
}

/**
 * Self-hosted engines whose server flags decide how good Janus's figures are.
 * The add-upstream drawer shows a one-line setup note and a link to the
 * matching section of the Self-hosted engines guide.
 */
const ENGINE_SETUP: Record<string, { note: MessageKey; anchor: string }> = {
  vlm: { note: 'adminUpstreams.engineSetup.vlm', anchor: 'vllm' },
  llama_cpp: { note: 'adminUpstreams.engineSetup.llamaCpp', anchor: 'llama-cpp-llama-server' },
  ollama: { note: 'adminUpstreams.engineSetup.ollama', anchor: 'ollama' },
  tei: { note: 'adminUpstreams.engineSetup.tei', anchor: 'hugging-face-tei' },
  comfyui: { note: 'adminUpstreams.engineSetup.comfyui', anchor: 'comfyui' },
  custom_engine: { note: 'adminUpstreams.engineSetup.customEngine', anchor: 'custom-engines' },
};

const ADAPTER_HELP_KEYS: Record<string, MessageKey> = {
  openai_compatible: 'adminUpstreams.adapterHelp.openaiCompatible',
  gemini: 'adminUpstreams.adapterHelp.gemini',
  anthropic: 'adminUpstreams.adapterHelp.anthropic',
  bedrock: 'adminUpstreams.adapterHelp.bedrock',
  vertex: 'adminUpstreams.adapterHelp.vertex',
  ollama: 'adminUpstreams.adapterHelp.ollama',
  vlm: 'adminUpstreams.adapterHelp.vlm',
  llama_cpp: 'adminUpstreams.adapterHelp.llamaCpp',
  tei: 'adminUpstreams.adapterHelp.tei',
  comfyui: 'adminUpstreams.adapterHelp.comfyui',
  custom_engine: 'adminUpstreams.adapterHelp.customEngine',
};

/** Sort accessors for the upstreams table; see useTableSort. */
const UPSTREAM_SORTS = {
  name: (u: Upstream) => u.name.toLowerCase(),
  provider: (u: Upstream) => providerLabel(u.adapter_type, u.base_url).toLowerCase(),
  health: (u: Upstream) => (u.last_error ? 0 : 1),
  models: (u: Upstream) => u.model_count ?? 0,
};

export function UpstreamsPage(): ReactNode {
  const localOnly = useLocalOnly();
  const queryClient = useQueryClient();
  const toast = useToast();
  const [search, setSearch] = useUrlState('q', '');
  const [creating, setCreating] = useState(false);
  const [deleting, setDeleting] = useState<Upstream | null>(null);
  const [refreshing, setRefreshing] = useState<string | null>(null);
  const [pricing, setPricing] = useState<Model | null>(null);
  const debounced = useDebounced(search);

  const upstreams = useQuery({
    queryKey: ['admin', 'upstreams'],
    queryFn: () => api.get<UpstreamsResponse>('/api/v1/admin/upstreams'),
  });

  // The open edit drawer is URL state (/admin/upstreams/:id), not component
  // state: deep links are shareable and the drawer survives a refresh. The
  // create drawer stays local — a new upstream has no id to address.
  const navigate = useNavigate();
  const location = useLocation();
  const { id: editId } = useParams();
  const editing: Upstream | 'new' | null = creating
    ? 'new'
    : editId
      ? ((upstreams.data?.upstreams ?? []).find((upstream) => upstream.id === editId) ?? null)
      : null;
  const openEdit = (upstream: Upstream) => navigate({ pathname: `/admin/upstreams/${upstream.id}`, search: location.search });
  const closeDrawer = () => {
    // While the rate-card dialog is stacked on top, Escape/scrim must close
    // only the dialog (its own handler), never the drawer underneath it.
    if (pricing) return;
    setCreating(false);
    if (editId) navigate({ pathname: '/admin/upstreams', search: location.search });
  };

  const remove = useMutation({
    mutationFn: ({ id, force, purgeGrants }: { id: string; name: string; force: boolean; purgeGrants: boolean }) =>
      api.del<{ models_disabled: number; managed_models_broken: string[]; grants_removed: number }>(
        `/api/v1/admin/upstreams/${id}${qs({ force: force ? 'true' : '', purge_grants: purgeGrants ? 'true' : '' })}`,
      ),
    onSuccess: (data, { name }) => {
      setDeleting(null);
      if (data.managed_models_broken.length > 0) {
        toast(t('adminUpstreams.deletedBrokeAliasesToast', { count: data.managed_models_broken.length }), 'danger');
      } else {
        toast(t('adminUpstreams.deletedToast', { name }));
      }
      void queryClient.invalidateQueries({ queryKey: ['admin'] });
    },
    onError: (error: Error) => toast(error.message, 'danger'),
  });

  const refresh = useMutation({
    mutationFn: (id: string) =>
      api.post<{ result: { models_found: number; models_new: number; error?: string } }>(`/api/v1/admin/upstreams/${id}/refresh`),
    onSuccess: (data) => {
      setRefreshing(null);
      if (data.result.error) {
        toast(t('adminUpstreams.discoveryFailed', { error: data.result.error }), 'danger');
      } else {
        toast(t('adminUpstreams.discoveryResult', { found: data.result.models_found, fresh: data.result.models_new }));
      }
      void queryClient.invalidateQueries({ queryKey: ['admin'] });
    },
    onError: (error: Error) => {
      setRefreshing(null);
      toast(error.message, 'danger');
    },
  });

  const matched = (upstreams.data?.upstreams ?? []).filter((upstream) => {
    const term = debounced.trim().toLowerCase();
    return !term || upstream.name.toLowerCase().includes(term) || upstream.base_url.toLowerCase().includes(term);
  });
  // The upstream list is returned whole, so sorting is client-side. Health
  // sorts by whether the last probe succeeded — "show me what is broken" is
  // the reason to sort this table at all.
  const { sorted: filtered, sort, setSort } = useTableSort(matched, UPSTREAM_SORTS, 'name_asc');

  return (
    <div className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">{t('adminUpstreams.title')}</h1>
          <p className="page-subtitle">{t(localOnly ? 'adminUpstreams.subtitleLocalOnly' : 'adminUpstreams.subtitle')}</p>
        </div>
        <div className="row" style={{ gap: 'var(--janus-space-2)' }}>
          <Link to="/admin/rules/headers" className="btn">
            Header policies
          </Link>
          <button type="button" className="btn btn-primary" onClick={() => setCreating(true)}>
            {t('adminUpstreams.add')}
          </button>
        </div>
      </header>

      <div className="row wrap">
        <SearchInput
          value={search}
          onChange={setSearch}
          placeholder={t('adminUpstreams.searchLabel')}
          label={t('adminUpstreams.searchLabel')}
        />
      </div>

      <section className="card card-flush">
        <AsyncSection
          query={upstreams}
          empty={{
            when: (data) => data.upstreams.length === 0,
            title: t('adminUpstreams.emptyTitle'),
            body: t('adminUpstreams.emptyBody'),
            action: (
              <button type="button" className="btn btn-primary" onClick={() => setCreating(true)}>
                {t('adminUpstreams.addFirst')}
              </button>
            ),
          }}
        >
          {() => (
            <Collection
              name="Upstreams"
              rows={filtered}
              rowKey={(upstream) => upstream.id}
              resetKey={sort + search}
              hideSearch
              columns={[
                { id: '0', label: '', value: (upstream) => upstream.name, render: () => null },
                { id: '1', label: '', value: (upstream) => upstream.base_url, render: () => null },
                { id: '2', label: '', value: (upstream) => upstream.adapter_type, render: () => null },
              ]}
            >
              {(visible) => (
                <div className="table-wrap">
                  <table className="data">
                    <thead>
                      <tr>
                        <SortHeader label={t('adminUpstreams.colName')} sortKey="name" active={sort} onSort={setSort} />
                        <SortHeader label={t('adminUpstreams.colProvider')} sortKey="provider" active={sort} onSort={setSort} />
                        <th scope="col">{t('adminUpstreams.colBaseUrl')}</th>
                        <th scope="col">{t('adminUpstreams.colCredential')}</th>
                        <SortHeader label={t('adminUpstreams.colHealth')} sortKey="health" active={sort} onSort={setSort} />
                        <SortHeader label={t('adminUpstreams.colModels')} sortKey="models" active={sort} onSort={setSort} />
                        <th scope="col">
                          <span className="sr-only">{t('tables.actions')}</span>
                        </th>
                      </tr>
                    </thead>
                    <tbody>
                      {visible.map((upstream) => (
                        <tr key={upstream.id}>
                          <td>
                            <button
                              type="button"
                              className="btn btn-ghost btn-sm"
                              style={{ padding: 0, minHeight: 'auto' }}
                              onClick={() => openEdit(upstream)}
                            >
                              {upstream.name}
                            </button>
                          </td>
                          <td className="small">{providerLabel(upstream.adapter_type, upstream.base_url)}</td>
                          <td className="small muted">
                            <Truncate as="div" maxWidth={200}>
                              {upstream.base_url}
                            </Truncate>
                          </td>
                          <td className="mono small muted">{upstream.api_key_mask || t('adminUpstreams.credentialNone')}</td>
                          <td>
                            <UpstreamHealth upstream={upstream} />
                          </td>
                          <td className="num small">{upstream.model_count}</td>
                          <td>
                            <RowActions>
                              <IconButton icon="edit" label={t('adminModels.edit')} onClick={() => openEdit(upstream)} />
                              <IconButton
                                icon="rotate"
                                label={
                                  refreshing === upstream.id ? t('adminUpstreams.discovering') : t('adminUpstreams.refreshModels')
                                }
                                onClick={() => {
                                  setRefreshing(upstream.id);
                                  refresh.mutate(upstream.id);
                                }}
                                disabled={refreshing === upstream.id}
                              />
                              <IconButton icon="delete" label={t('tables.delete')} danger onClick={() => setDeleting(upstream)} />
                            </RowActions>
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
            </Collection>
          )}
        </AsyncSection>
      </section>

      <UpstreamDrawer
        value={editing}
        adapterTypes={upstreams.data?.adapter_types ?? []}
        onClose={closeDrawer}
        onSaved={() => {
          closeDrawer();
          void queryClient.invalidateQueries({ queryKey: ['admin'] });
        }}
        onEditRates={setPricing}
      />

      <RateCardDialog
        model={pricing}
        onClose={() => setPricing(null)}
        onSaved={() => {
          setPricing(null);
          void queryClient.invalidateQueries({ queryKey: ['admin', 'models'] });
          void queryClient.invalidateQueries({ queryKey: ['models'] });
        }}
      />

      <DeleteUpstreamDialog
        key={deleting?.id ?? 'none'}
        upstream={deleting}
        onClose={() => setDeleting(null)}
        busy={remove.isPending}
        onConfirm={(options) => {
          if (deleting) remove.mutate({ id: deleting.id, name: deleting.name, ...options });
        }}
      />
    </div>
  );
}

/** Blast radius of deleting one upstream, from GET /admin/upstreams/{id}/dependents. */
interface UpstreamDependents {
  models: Array<{ id: string; name: string; display_name: string; status: string }>;
  managed_models: Array<{ id: string; name: string; status: string; target_model_name: string }>;
  grant_count: number;
  blocking_managed_models: number;
}

/** Picks the singular or plural message for a count. */
function counted(count: number, one: MessageKey, many: MessageKey): string {
  return t(count === 1 ? one : many, { count });
}

/**
 * Delete confirmation that shows what the delete breaks before the admin
 * commits: the models that turn off, the managed models that stop working
 * (each with a link to fix it first; enabled ones block the delete unless the
 * admin explicitly chooses "Delete anyway"), and the grants left behind (with
 * an opt-in to remove them). Typing the name is required only when something
 * in use breaks.
 */
function DeleteUpstreamDialog({
  upstream,
  onClose,
  onConfirm,
  busy,
}: {
  upstream: Upstream | null;
  onClose: () => void;
  onConfirm: (options: { force: boolean; purgeGrants: boolean }) => void;
  busy: boolean;
}): ReactNode {
  // The caller keys this component by upstream id, so the choices below start
  // unticked for every upstream: a "Delete anyway" ticked for one never
  // carries over to the next.
  const [force, setForce] = useState(false);
  const [purgeGrants, setPurgeGrants] = useState(false);
  const [typed, setTyped] = useState('');
  const typedRef = useRef<HTMLInputElement>(null);
  const dependents = useQuery({
    queryKey: ['admin', 'upstreams', upstream?.id, 'dependents'],
    queryFn: () => api.get<UpstreamDependents>(`/api/v1/admin/upstreams/${upstream?.id}/dependents`),
    enabled: Boolean(upstream),
  });
  const deps = dependents.data;
  const name = upstream?.name ?? '';
  const blocking = deps?.blocking_managed_models ?? 0;
  const inUse = deps?.models.filter((m) => m.status === 'enabled').length ?? 0;
  const aliases = [
    ...(deps?.managed_models.filter((mm) => mm.status === 'enabled') ?? []),
    ...(deps?.managed_models.filter((mm) => mm.status !== 'enabled') ?? []),
  ];
  // Typing the name is a speed bump for deletes that break something in use.
  // An upstream with nothing live on it deletes with one click.
  const needsTyped = Boolean(deps) && (inUse > 0 || blocking > 0);
  const ready =
    Boolean(deps) &&
    !dependents.isFetching &&
    !dependents.isError &&
    (!needsTyped || typed.trim() === name) &&
    (blocking === 0 || force);

  // Focus starts on Cancel (the safe choice); once the check shows the name
  // must be typed, move to that field unless the admin has moved on already.
  useEffect(() => {
    if (!needsTyped) return;
    const active = document.activeElement;
    if (!active || active === document.body || active.hasAttribute('data-autofocus')) typedRef.current?.focus();
  }, [needsTyped]);

  return (
    <Modal
      open={Boolean(upstream)}
      onClose={busy ? () => undefined : onClose}
      title={t('adminUpstreams.deleteTitle', { name })}
      footer={
        <>
          <button type="button" className="btn" onClick={onClose} disabled={busy} data-autofocus>
            {t('common.cancel')}
          </button>
          <button
            type="button"
            className="btn btn-danger"
            onClick={() => onConfirm({ force: blocking > 0 && force, purgeGrants })}
            disabled={!ready || busy}
          >
            {busy ? t('adminUpstreams.deleting') : t('adminUpstreams.deleteConfirm')}
          </button>
        </>
      }
    >
      <p className="secondary" style={{ margin: 0 }}>
        {t('adminUpstreams.deleteConsequence', { name })}
      </p>
      {dependents.isPending ? (
        <p className="small muted" role="status" style={{ margin: 0 }}>
          {t('adminUpstreams.dependentsLoading', { name })}
        </p>
      ) : dependents.isError ? (
        <div className="banner banner-danger delete-check-failed" role="alert">
          <span>{t('adminUpstreams.dependentsFailed', { name })}</span>
          <button type="button" className="btn btn-sm" onClick={() => void dependents.refetch()} disabled={dependents.isFetching}>
            {t('common.tryAgain')}
          </button>
        </div>
      ) : deps ? (
        <div className="stack delete-upstream" data-testid="upstream-dependents">
          <ul className="delete-impact">
            <li>
              {deps.models.length > 0 ? (
                <details>
                  <summary>
                    <strong>
                      {counted(deps.models.length, 'adminUpstreams.impactModelsOne', 'adminUpstreams.impactModels')}
                    </strong>
                    {inUse > 0 ? (
                      <span className="muted"> · {t('adminUpstreams.impactModelsInUse', { count: inUse })}</span>
                    ) : null}
                  </summary>
                  <Collection
                    compact
                    name="Affected models"
                    rows={deps.models}
                    rowKey={(m) => m.id}
                    columns={[
                      {
                        id: 'name',
                        label: 'Model',
                        value: (m) => `${m.display_name} ${m.name}`,
                        render: (m) => m.display_name || m.name,
                      },
                      { id: 'status', label: 'Status', value: (m) => m.status, render: (m) => m.status },
                    ]}
                  >
                    {(visible) => (
                      <ul className="delete-impact-rows">
                        {visible.map((m) => (
                          <li key={m.id}>
                            <span className="mono">{m.display_name || m.name}</span>
                            {m.status === 'enabled' ? null : (
                              <span className="muted small">
                                {m.status === 'pending_approval' ? t('adminModels.pendingApproval') : titleCase(m.status)}
                              </span>
                            )}
                          </li>
                        ))}
                      </ul>
                    )}
                  </Collection>
                </details>
              ) : (
                <span className="muted">{t('adminUpstreams.impactNoModels')}</span>
              )}
            </li>
            {deps.grant_count > 0 ? (
              <li>
                <label className="delete-choice">
                  <input type="checkbox" checked={purgeGrants} onChange={(e) => setPurgeGrants(e.target.checked)} />
                  <span>
                    {counted(deps.grant_count, 'adminUpstreams.impactGrantsOne', 'adminUpstreams.impactGrants')}
                    <span className="small muted delete-choice-hint">{t('adminUpstreams.impactGrantsHint')}</span>
                  </span>
                </label>
              </li>
            ) : null}
            {aliases.length > 0 ? (
              <li>
                <strong className={blocking > 0 ? 'delete-impact-danger' : undefined}>
                  {blocking > 0
                    ? counted(blocking, 'adminUpstreams.impactAliasesOne', 'adminUpstreams.impactAliases')
                    : t('adminUpstreams.impactAliasesAllOff', { count: aliases.length })}
                </strong>
                {blocking > 0 ? (
                  <span className="small delete-impact-hint" role="alert">
                    {t(blocking === 1 ? 'adminUpstreams.blockerHintOne' : 'adminUpstreams.blockerHint')}
                  </span>
                ) : null}
                <Collection
                  compact
                  name="Affected managed models"
                  rows={aliases}
                  rowKey={(mm) => mm.id}
                  columns={[
                    { id: 'name', label: 'Managed model', value: (mm) => mm.name, render: (mm) => mm.name },
                    { id: 'target', label: 'Target', value: (mm) => mm.target_model_name, render: (mm) => mm.target_model_name },
                    { id: 'status', label: 'Status', value: (mm) => mm.status, render: (mm) => mm.status },
                  ]}
                >
                  {(visible) => (
                    <ul className="delete-impact-rows">
                      {visible.map((mm) => (
                        <li key={mm.id}>
                          <span className="delete-impact-alias">
                            <span className="mono">{mm.name}</span>
                            <span className="muted small">
                              {' → '}
                              {mm.target_model_name}
                              {mm.status !== 'enabled' ? ` · ${t('adminUpstreams.impactAliasOff')}` : ''}
                            </span>
                          </span>
                          <Link
                            to={`/admin/managed-models?q=${encodeURIComponent(mm.name)}`}
                            className="btn btn-sm"
                            aria-label={t('adminUpstreams.impactFixLabel', { name: mm.name })}
                            onClick={onClose}
                          >
                            {t('adminUpstreams.impactFix')}
                          </Link>
                        </li>
                      ))}
                    </ul>
                  )}
                </Collection>
              </li>
            ) : null}
          </ul>
          {blocking > 0 ? (
            <label className="delete-choice delete-force">
              <input type="checkbox" checked={force} onChange={(e) => setForce(e.target.checked)} />
              <span>
                {counted(blocking, 'adminUpstreams.forceDeleteOne', 'adminUpstreams.forceDelete')}
                <span className="small delete-choice-hint">
                  {t(blocking === 1 ? 'adminUpstreams.forceHintOne' : 'adminUpstreams.forceHint')}
                </span>
              </span>
            </label>
          ) : null}
          {needsTyped ? (
            <label className="field">
              <span className="field-label">
                {t('confirmDialog.typePrefix')} <strong className="mono">{name}</strong> {t('confirmDialog.typeSuffix')}
              </span>
              <input
                ref={typedRef}
                className="input"
                value={typed}
                onChange={(event) => setTyped(event.target.value)}
                autoComplete="off"
                spellCheck={false}
              />
            </label>
          ) : null}
        </div>
      ) : null}
    </Modal>
  );
}

function UpstreamDrawer({
  value,
  adapterTypes,
  onClose,
  onSaved,
  onEditRates,
}: {
  value: Upstream | 'new' | null;
  adapterTypes: string[];
  onClose: () => void;
  onSaved: () => void;
  onEditRates: (model: Model) => void;
}): ReactNode {
  const isNew = value === 'new';
  const existing = value && value !== 'new' ? value : null;
  // Local-only mode (JANUS_LOCAL_ONLY): the per-upstream rate-card section is
  // a pricing surface and stays hidden.
  const localOnly = useLocalOnly();
  const toast = useToast();

  // Rate cards for the models discovered on this upstream. Fetched only while
  // the drawer shows an existing upstream — a new one has no models yet.
  const models = useQuery({
    queryKey: ['admin', 'models', 'by-upstream', existing?.id ?? ''],
    queryFn: () => listAdminModels({ upstream_id: existing?.id ?? '' }),
    enabled: Boolean(existing),
  });

  const presets = availablePresets(adapterTypes, titleCase);
  const [name, setName] = useState('');
  const [presetId, setPresetId] = useState('');
  const [adapterType, setAdapterType] = useState('openai_compatible');
  const [baseURL, setBaseURL] = useState('');
  const [apiKey, setApiKey] = useState('');
  const [enabled, setEnabled] = useState(true);
  const [untrusted, setUntrusted] = useState(false);
  const [conditions, setConditions] = useState<ConditionDraft>(conditionDraft());
  const [touched, setTouched] = useState(false);
  // Whether this edition/profile offers "Allow untrusted certificate".
  const trust = useQuery({
    queryKey: ['admin', 'certificates'],
    queryFn: () => api.get<{ untrusted_tls_available: boolean }>('/api/v1/admin/certificates'),
    enabled: Boolean(value),
    staleTime: 60_000,
  });
  const untrustedAvailable = trust.data?.untrusted_tls_available ?? false;
  const [initialised, setInitialised] = useState<string | null>(null);
  // ComfyUI and custom engine upstreams have a second tab: their workflow
  // templates or their model templates.
  const [tab, setTab] = useState<'settings' | 'workflows'>('settings');
  const isCustomEngine = existing?.adapter_type === 'custom_engine';
  const isComfy = existing?.adapter_type === 'comfyui' || isCustomEngine;
  // The custom engine model builder reports unsaved edits (null when clean,
  // else the model's name) so closing the drawer or switching to Settings can
  // ask first: both drop the builder and its edits.
  const [builderDirty, setBuilderDirty] = useState<string | null>(null);
  const [pendingLeave, setPendingLeave] = useState<'close' | 'settings' | null>(null);
  const onBuilderDirty = useCallback((dirty: boolean, modelName: string) => {
    setBuilderDirty(dirty ? modelName : null);
  }, []);

  // Reset the form whenever an upstream is opened. Closing forgets the last
  // one, so discarded edits (a typed API key too) are not there next time.
  const key = existing?.id ?? (isNew ? 'new' : '');
  if (!value && initialised !== null) {
    setInitialised(null);
    setApiKey('');
  }
  if (value && initialised !== key) {
    setInitialised(key);
    const first = presets[0];
    setName(existing?.name ?? first?.name ?? '');
    setPresetId(existing ? '' : (first?.id ?? ''));
    setAdapterType(existing?.adapter_type ?? first?.adapterType ?? 'openai_compatible');
    setBaseURL(existing?.base_url ?? first?.baseURL ?? '');
    setApiKey('');
    setEnabled(existing?.enabled ?? true);
    setUntrusted(existing?.allow_untrusted_tls ?? false);
    setConditions(conditionDraft(existing?.billing_conditions));
    setTouched(false);
    setTab('settings');
    setBuilderDirty(null);
    setPendingLeave(null);
  }

  const preset: ProviderPreset | undefined = isNew
    ? presets.find((p) => p.id === presetId)
    : existing
      ? presetForUpstream(existing.adapter_type, existing.base_url)
      : undefined;
  // Picking a provider fills in its documented base URL and a suggested name.
  // A value the admin typed themselves is kept: only a field that is empty or
  // still holds the previous provider's suggestion is replaced.
  const choosePreset = (id: string) => {
    const next = presets.find((p) => p.id === id);
    if (!next) return;
    const previous = presets.find((p) => p.id === presetId);
    setPresetId(id);
    setAdapterType(next.adapterType);
    if (!baseURL.trim() || baseURL === previous?.baseURL) setBaseURL(next.baseURL);
    if (!name.trim() || name === previous?.name) setName(next.name);
  };

  const dirty =
    Boolean(value) &&
    (isNew
      ? apiKey !== '' ||
        name !== (preset?.name ?? '') ||
        baseURL !== (preset?.baseURL ?? '') ||
        !sameConditions(conditions, undefined)
      : name !== (existing?.name ?? '') ||
        baseURL !== (existing?.base_url ?? '') ||
        apiKey !== '' ||
        untrusted !== (existing?.allow_untrusted_tls ?? false) ||
        !sameConditions(conditions, existing?.billing_conditions));
  useUnsavedGuard(dirty);

  const nameError = touched && !name.trim() ? t('adminUpstreams.nameError') : undefined;
  const urlError = touched && !/^https?:\/\/.+/.test(baseURL.trim()) ? t('adminUpstreams.baseUrlError') : undefined;
  const valid =
    Boolean(name.trim()) && /^https?:\/\/.+/.test(baseURL.trim()) && Object.keys(conditionErrors(conditions)).length === 0;

  const save = useMutation({
    mutationFn: () =>
      isNew
        ? api.post('/api/v1/admin/upstreams', {
            name: name.trim(),
            adapter_type: adapterType,
            base_url: baseURL.trim(),
            api_key: apiKey,
            ...(untrusted ? { allow_untrusted_tls: true } : {}),
            ...(sameConditions(conditions, undefined) ? {} : { billing_conditions: conditionsPatch(conditions) }),
          })
        : api.put(`/api/v1/admin/upstreams/${existing?.id}`, {
            name: name.trim(),
            base_url: baseURL.trim(),
            api_key: apiKey,
            enabled,
            ...(untrustedAvailable || existing?.allow_untrusted_tls ? { allow_untrusted_tls: untrusted } : {}),
            ...(sameConditions(conditions, existing?.billing_conditions)
              ? {}
              : { billing_conditions: conditionsPatch(conditions) }),
          }),
    onSuccess: () => {
      toast(isNew ? t('adminUpstreams.createdToast') : t('adminUpstreams.updatedToast'));
      onSaved();
    },
    onError: (error: Error) => toast(error.message, 'danger'),
  });

  if (!value) return null;

  const builderOpen = isCustomEngine && tab === 'workflows' && builderDirty !== null;
  const leave = (action: 'close' | 'settings') => {
    setPendingLeave(null);
    setBuilderDirty(null);
    if (action === 'close') onClose();
    else setTab('settings');
  };
  const guardedClose = () => {
    // While the leave dialog is open, its own Escape/scrim handling applies.
    if (pendingLeave) return;
    if (builderOpen) setPendingLeave('close');
    else onClose();
  };
  const chooseTab = (tabKey: 'settings' | 'workflows') => {
    if (tabKey === 'settings' && builderOpen) setPendingLeave('settings');
    else setTab(tabKey);
  };

  const title = isNew ? t('adminUpstreams.add') : t('adminUpstreams.drawerEditTitle', { name: existing?.name ?? '' });
  const comfyTabs =
    isComfy && existing ? (
      <nav className="row" aria-label={title}>
        {(['settings', 'workflows'] as const).map((tabKey) => (
          <button
            key={tabKey}
            type="button"
            // Full-size tap targets: these switch the whole drawer, also on a phone.
            style={{ minHeight: 44 }}
            className={tab === tabKey ? 'btn btn-sm btn-primary' : 'btn btn-sm'}
            aria-current={tab === tabKey ? 'page' : undefined}
            onClick={() => chooseTab(tabKey)}
          >
            {tabKey === 'settings'
              ? t('adminUpstreams.tabSettings')
              : isCustomEngine
                ? t('adminUpstreams.tabModels')
                : t('adminUpstreams.tabWorkflows')}
          </button>
        ))}
      </nav>
    ) : null;
  if (isComfy && existing && tab === 'workflows') {
    // The settings form stays in this component's state while the
    // Workflows tab shows.
    return (
      <Drawer open onClose={guardedClose} wide title={title}>
        {comfyTabs}
        {isCustomEngine ? (
          <CustomEngineModels upstream={existing} onDirtyChange={onBuilderDirty} />
        ) : (
          <ComfyWorkflows upstream={existing} />
        )}
        <ConfirmDialog
          open={pendingLeave !== null}
          onClose={() => setPendingLeave(null)}
          onConfirm={() => leave(pendingLeave ?? 'close')}
          title={t('adminUpstreams.leaveTitle')}
          consequence={
            builderDirty ? t('adminUpstreams.leaveBody', { name: builderDirty }) : t('adminUpstreams.leaveBodyUnnamed')
          }
          confirmLabel={t('adminUpstreams.leave')}
          cancelLabel={t('adminUpstreams.keepEditing')}
        />
      </Drawer>
    );
  }

  return (
    <Drawer
      open
      onClose={onClose}
      title={isNew ? t('adminUpstreams.add') : t('adminUpstreams.drawerEditTitle', { name: existing?.name ?? '' })}
    >
      {comfyTabs}
      <Field label={t('adminUpstreams.colName')} required error={nameError} hint={t('adminUpstreams.nameHint')}>
        <input
          className="input"
          value={name}
          onChange={(event) => setName(event.target.value)}
          onBlur={() => setTouched(true)}
          aria-invalid={Boolean(nameError)}
          placeholder={t('adminUpstreams.namePlaceholder')}
        />
      </Field>

      <Field
        label={t('adminUpstreams.providerLabel')}
        hint={
          isNew
            ? ADAPTER_HELP_KEYS[adapterType]
              ? t(ADAPTER_HELP_KEYS[adapterType])
              : t('adminUpstreams.providerHintDefault')
            : t('adminUpstreams.providerHintLocked')
        }
      >
        {isNew ? (
          <select className="select" value={presetId} onChange={(event) => choosePreset(event.target.value)}>
            {(['cloud', 'selfHosted', 'other'] as const).map((group) => {
              const items = presets.filter((p) => p.group === group);
              return items.length ? (
                <optgroup key={group} label={t(`adminUpstreams.presetGroup.${group}`)}>
                  {items.map((p) => (
                    <option key={p.id} value={p.id}>
                      {p.label}
                    </option>
                  ))}
                </optgroup>
              ) : null;
            })}
          </select>
        ) : (
          <select className="select" value={adapterType} disabled>
            <option value={adapterType}>{preset?.label ?? titleCase(adapterType)}</option>
          </select>
        )}
      </Field>

      {ENGINE_SETUP[adapterType] ? (
        <p className="engine-setup-note small" data-testid="engine-setup-note">
          {t(ENGINE_SETUP[adapterType].note)}{' '}
          <Link to={`/docs/admin/self-hosted-engines#${ENGINE_SETUP[adapterType].anchor}`} target="_blank" rel="noreferrer">
            {t('adminUpstreams.engineSetupLink')}
          </Link>
        </p>
      ) : null}

      <Field
        label={t('adminUpstreams.colBaseUrl')}
        required
        error={urlError}
        hint={isNew && preset?.baseURL ? t('adminUpstreams.baseUrlHintPreset') : t('adminUpstreams.baseUrlHint')}
      >
        <input
          className="input"
          value={baseURL}
          onChange={(event) => setBaseURL(event.target.value)}
          onBlur={() => setTouched(true)}
          aria-invalid={Boolean(urlError)}
          placeholder={preset?.placeholder ?? preset?.baseURL ?? 'https://api.openai.com/v1'}
          inputMode="url"
        />
      </Field>

      <Field
        label={isNew ? t('adminUpstreams.credentialLabel') : t('adminUpstreams.replaceCredentialLabel')}
        hint={
          isNew
            ? t('adminUpstreams.credentialHintNew')
            : t('adminUpstreams.credentialHintExisting', {
                mask: existing?.api_key_mask || t('adminUpstreams.credentialUnset'),
              })
        }
      >
        <input
          className="input"
          type="password"
          value={apiKey}
          onChange={(event) => setApiKey(event.target.value)}
          placeholder={isNew ? 'sk-…' : t('adminUpstreams.credentialPlaceholderKeep')}
          autoComplete="new-password"
        />
      </Field>

      {!isNew ? (
        <label className="switch">
          <input type="checkbox" checked={enabled} onChange={(event) => setEnabled(event.target.checked)} />
          <span>{t('adminUpstreams.enabledSwitch')}</span>
        </label>
      ) : null}

      {(untrustedAvailable || existing?.allow_untrusted_tls) && baseURL.trim().startsWith('https://') ? (
        <div className="stack" style={{ gap: 'var(--janus-space-1)' }}>
          <label className="switch">
            <input type="checkbox" checked={untrusted} onChange={(event) => setUntrusted(event.target.checked)} />
            <span>{t('adminUpstreams.untrustedSwitch')}</span>
          </label>
          <span className="small muted">
            {untrustedAvailable ? t('adminUpstreams.untrustedHint') : t('adminUpstreams.untrustedRefused')}
          </span>
        </div>
      ) : null}

      {!localOnly ? (
        <BillingConditionsFields
          value={conditions}
          onChange={setConditions}
          hint={t('billingConditions.upstreamHint')}
          disabled={save.isPending}
          showErrors={touched}
        />
      ) : null}

      <div className="row" style={{ marginTop: 'var(--janus-space-4)' }}>
        <button
          type="button"
          className="btn btn-primary"
          onClick={() => {
            setTouched(true);
            if (valid) save.mutate();
          }}
          disabled={save.isPending}
        >
          {save.isPending ? t('tables.saving') : isNew ? t('adminUpstreams.createAndDiscover') : t('adminUpstreams.saveChanges')}
        </button>
        <button type="button" className="btn" onClick={onClose} disabled={save.isPending}>
          {t('common.cancel')}
        </button>
      </div>

      {existing ? (
        <p className="small muted">
          {t('adminUpstreams.lastChecked', {
            time: existing.last_check_at ? formatDateTime(existing.last_check_at) : t('adminUpstreams.never'),
          })}
          {existing.last_error ? ` — ${existing.last_error}` : ''}
        </p>
      ) : null}

      {existing && !localOnly ? (
        <section aria-label={t('adminUpstreams.rateCardsTitle')} style={{ marginTop: 'var(--janus-space-4)' }}>
          <h3>{t('adminUpstreams.rateCardsTitle')}</h3>
          <p className="small muted">{t('adminUpstreams.rateCardsIntro')}</p>
          <AsyncSection
            query={models}
            empty={{
              when: (data) => data.models.length === 0,
              title: t('adminUpstreams.rateCardsEmptyTitle'),
              body: t('adminUpstreams.rateCardsEmptyBody'),
            }}
          >
            {(data) => (
              <Collection
                name="Upstream models"
                rows={data.models}
                rowKey={(model) => model.id}
                columns={[
                  { id: 'name', label: t('tables.model'), value: (model) => model.name, render: (model) => <>{model.name}</> },
                  {
                    id: 'input',
                    label: t('adminModels.colInputRate'),
                    value: (model) => model.rate_in_nanousd,
                    render: (model) => <>{formatModelRate(model, 'rate_in_nanousd')}</>,
                  },
                  {
                    id: 'output',
                    label: t('adminModels.colOutputRate'),
                    value: (model) => model.rate_out_nanousd,
                    render: (model) => <>{formatModelRate(model, 'rate_out_nanousd')}</>,
                  },
                  {
                    id: 'actions',
                    label: t('tables.actions'),
                    render: (model) => (
                      <>
                        <button type="button" className="btn btn-ghost btn-sm" onClick={() => onEditRates(model)}>
                          {t('adminUpstreams.editRates')}
                        </button>
                      </>
                    ),
                  },
                ]}
              />
            )}
          </AsyncSection>
        </section>
      ) : null}
    </Drawer>
  );
}

/**
 * Health cell: the state, and for a failing upstream the reason and when it
 * was last checked, right in its row. A disabled upstream is not checked, so
 * its old error is history, not a problem; it shows as a muted note only.
 */
function UpstreamHealth({ upstream }: { upstream: Upstream }): ReactNode {
  if (!upstream.enabled) {
    return (
      <div className="upstream-health">
        <Badge tone="neutral">{t('tables.disabled')}</Badge>
        {upstream.last_error ? (
          <span className="small muted upstream-health-reason" title={upstream.last_error}>
            Last error: {upstream.last_error}
          </span>
        ) : null}
      </div>
    );
  }
  if (upstream.last_error) {
    return (
      <div className="upstream-health">
        <Badge tone="danger" dot>
          {t('adminUpstreams.unreachable')}
        </Badge>
        <span className="small upstream-health-reason upstream-health-error" title={upstream.last_error}>
          {upstream.last_error}
        </span>
        <span className="small muted">checked {formatRelative(notAfterNow(upstream.last_check_at))}</span>
      </div>
    );
  }
  if (upstream.last_check_at) {
    return (
      <Badge tone="success" dot>
        {upstream.last_latency_ms} ms
      </Badge>
    );
  }
  return <Badge tone="neutral">{t('adminUpstreams.notChecked')}</Badge>;
}

/** A check time a few seconds ahead of this computer's clock reads as now, not "in 32 seconds". */
function notAfterNow(value: string | undefined): string | undefined {
  if (!value) return value;
  const at = new Date(value).getTime();
  return Number.isFinite(at) && at > Date.now() ? new Date().toISOString() : value;
}
