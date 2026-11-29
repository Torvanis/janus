import { useState, type ReactNode } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { api } from '../../lib/api';
import type { Upstream } from '../../lib/types';
import { formatDateTime } from '../../lib/format';
import { AsyncSection, Badge, Field, useToast } from '../../components/ui';
import { IconButton, RowActions } from '../../components/IconButton';
import { t } from '../../lib/i18n';

/** The mapping, outputs, defaults and limits of a ComfyUI template. */
export interface ComfyConfig {
  params: Record<string, string[]>;
  outputs: string[];
  defaults: Record<string, number | string>;
  limits: Record<string, number>;
}

export interface ComfyProblem {
  field: string;
  message: string;
}

export interface ComfyReport {
  errors: ComfyProblem[] | null;
  warnings: ComfyProblem[] | null;
  denied?: string[];
  checked_against_engine: boolean;
}

export interface ComfyWorkflow {
  id: string;
  name: string;
  description: string;
  modality: 'image' | 'video' | 'audio';
  workflow: unknown;
  config: ComfyConfig;
  allow_unsafe_nodes: boolean;
  warnings: ComfyProblem[];
  example: boolean;
  model_id?: string;
  model_status?: string;
  updated_at: string;
}

export interface ComfyStarter {
  key: string;
  name: string;
  description: string;
  modality: string;
  model_files: string[];
}

interface WorkflowsResponse {
  workflows: ComfyWorkflow[];
  starters: ComfyStarter[];
  params: string[];
  denied_nodes: string[];
}

interface StatusResponse {
  reachable: boolean;
  error?: string;
  version?: string;
  devices?: { name: string; vram_total: number; vram_free: number }[];
  queue_running?: number;
  queue_pending?: number;
}

interface TestResponse {
  ok: boolean;
  content_type?: string;
  data_url?: string;
  elapsed_ms: number;
  engine_ms: number;
  seed?: number;
}

const DEFAULT_FIELDS = ['width', 'height', 'batch', 'steps', 'cfg', 'denoise', 'frames', 'fps', 'seconds'] as const;
const LIMIT_FIELDS = [
  'max_width',
  'max_height',
  'max_batch',
  'max_steps',
  'max_frames',
  'max_seconds',
  'size_multiple',
  'frame_step',
  'frame_offset',
  'max_queue',
  'timeout_seconds',
] as const;

const emptyConfig = (): ComfyConfig => ({ params: {}, outputs: [], defaults: {}, limits: {} });

/** Editor state: text fields, turned into a payload on save. */
interface Draft {
  id?: string;
  name: string;
  description: string;
  modality: string;
  workflow: string;
  params: Record<string, string>;
  outputs: string;
  defaults: Record<string, string>;
  limits: Record<string, string>;
  allowUnsafe: boolean;
  example: boolean;
}

function draftFrom(w?: ComfyWorkflow): Draft {
  const c = w?.config ?? emptyConfig();
  const params: Record<string, string> = {};
  for (const [k, v] of Object.entries(c.params ?? {})) params[k] = v.join(', ');
  const defaults: Record<string, string> = {};
  for (const [k, v] of Object.entries(c.defaults ?? {})) defaults[k] = String(v);
  const limits: Record<string, string> = {};
  for (const [k, v] of Object.entries(c.limits ?? {})) limits[k] = String(v);
  return {
    id: w?.id,
    name: w?.name ?? '',
    description: w?.description ?? '',
    modality: w?.modality ?? 'image',
    workflow: w ? JSON.stringify(w.workflow, null, 2) : '',
    params,
    outputs: (c.outputs ?? []).join(', '),
    defaults,
    limits,
    allowUnsafe: w?.allow_unsafe_nodes ?? false,
    example: w?.example ?? false,
  };
}

function configFrom(d: Draft): ComfyConfig {
  const split = (s: string) =>
    s
      .split(',')
      .map((x) => x.trim())
      .filter(Boolean);
  const params: Record<string, string[]> = {};
  for (const [k, v] of Object.entries(d.params)) {
    const paths = split(v);
    if (paths.length) params[k] = paths;
  }
  const defaults: Record<string, number | string> = {};
  for (const [k, v] of Object.entries(d.defaults)) {
    if (v.trim() === '') continue;
    defaults[k] = k === 'negative_prompt' ? v : Number(v);
  }
  const limits: Record<string, number> = {};
  for (const [k, v] of Object.entries(d.limits)) {
    if (v.trim() !== '') limits[k] = Number(v);
  }
  return { params, outputs: split(d.outputs), defaults, limits };
}

function draftFromSuggestion(d: Draft, s: { modality: string; config: ComfyConfig }): Draft {
  const filled = draftFrom({
    ...({} as ComfyWorkflow),
    config: s.config,
    modality: s.modality as Draft['modality'],
  } as ComfyWorkflow);
  return {
    ...d,
    modality: s.modality,
    params: filled.params,
    outputs: filled.outputs,
    defaults: filled.defaults,
    limits: filled.limits,
  };
}

/** Upstreams → a ComfyUI upstream → Workflows. */
export function ComfyWorkflows({ upstream }: { upstream: Upstream }): ReactNode {
  const base = `/api/v1/admin/upstreams/${upstream.id}/comfyui`;
  const queryClient = useQueryClient();
  const toast = useToast();
  const [draft, setDraft] = useState<Draft | null>(null);
  const [report, setReport] = useState<ComfyReport | null>(null);
  const [saveError, setSaveError] = useState('');
  const [testing, setTesting] = useState<string | null>(null);
  const [testResult, setTestResult] = useState<{ id: string; result?: TestResponse; error?: string } | null>(null);

  const list = useQuery({
    queryKey: ['admin', 'comfyui', upstream.id],
    queryFn: () => api.get<WorkflowsResponse>(`${base}/workflows`),
  });
  const status = useQuery({
    queryKey: ['admin', 'comfyui', upstream.id, 'status'],
    queryFn: () => api.get<StatusResponse>(`${base}/status`),
    staleTime: 15_000,
  });
  const refresh = () => {
    void queryClient.invalidateQueries({ queryKey: ['admin', 'comfyui', upstream.id] });
    void queryClient.invalidateQueries({ queryKey: ['admin', 'models'] });
    void queryClient.invalidateQueries({ queryKey: ['admin', 'upstreams'] });
  };

  const payloadOf = (d: Draft) => {
    let workflow: unknown = d.workflow;
    try {
      workflow = JSON.parse(d.workflow);
    } catch {
      // Sent as text: the server explains what is wrong with it.
    }
    return {
      name: d.name.trim(),
      description: d.description,
      modality: d.modality,
      workflow,
      config: configFrom(d),
      allow_unsafe_nodes: d.allowUnsafe,
      example: d.example,
    };
  };

  const save = useMutation({
    mutationFn: (d: Draft) =>
      d.id ? api.put(`${base}/workflows/${d.id}`, payloadOf(d)) : api.post(`${base}/workflows`, payloadOf(d)),
    onSuccess: () => {
      toast(t('adminComfy.savedToast'));
      setDraft(null);
      setReport(null);
      setSaveError('');
      refresh();
    },
    onError: (error: Error) => setSaveError(error.message),
  });

  const check = useMutation({
    mutationFn: (d: Draft) =>
      api.post<{ report: ComfyReport; suggestion: { modality: string; config: ComfyConfig; notes: string[] | null } }>(
        `${base}/check`,
        { ...payloadOf(d), config: configFrom(d) },
      ),
    onError: (error: Error) => setSaveError(error.message),
  });

  const suggest = () => {
    if (!draft) return;
    setSaveError('');
    check.mutate(
      { ...draft, params: {}, outputs: '' },
      {
        onSuccess: (res) => {
          setDraft((d) => (d ? draftFromSuggestion(d, res.suggestion) : d));
          setReport(res.report);
        },
      },
    );
  };
  const runCheck = () => {
    if (!draft) return;
    setSaveError('');
    check.mutate(draft, { onSuccess: (res) => setReport(res.report) });
  };

  const addStarter = useMutation({
    mutationFn: (key: string) => api.post(`${base}/workflows`, { starter: key }),
    onSuccess: () => {
      toast(t('adminComfy.exampleAddedToast'));
      refresh();
    },
    onError: (error: Error) => toast(error.message, 'danger'),
  });

  const remove = useMutation({
    mutationFn: (id: string) => api.del(`${base}/workflows/${id}`),
    onSuccess: () => {
      toast(t('adminComfy.deletedToast'));
      refresh();
    },
    onError: (error: Error) => toast(error.message, 'danger'),
  });

  const runTest = async (w: ComfyWorkflow) => {
    setTesting(w.id);
    setTestResult(null);
    try {
      const result = await api.post<TestResponse>(`${base}/workflows/${w.id}/test`, {});
      setTestResult({ id: w.id, result });
    } catch (error) {
      setTestResult({ id: w.id, error: (error as Error).message });
    } finally {
      setTesting(null);
    }
  };

  const set = (patch: Partial<Draft>) => setDraft((d) => (d ? { ...d, ...patch } : d));

  if (draft) {
    const params = list.data?.params ?? [];
    return (
      <section aria-label={t('adminComfy.editorTitle')} className="stack">
        <h3>{draft.id ? t('adminComfy.editTitle', { name: draft.name }) : t('adminComfy.newTitle')}</h3>
        <Field label={t('adminComfy.nameLabel')} hint={t('adminComfy.nameHint')} required>
          <input
            className="input"
            aria-label={t('adminComfy.nameLabel')}
            value={draft.name}
            onChange={(e) => set({ name: e.target.value })}
            placeholder="sdxl-txt2img"
          />
        </Field>
        <Field label={t('adminComfy.descriptionLabel')}>
          <input
            className="input"
            aria-label={t('adminComfy.descriptionLabel')}
            value={draft.description}
            onChange={(e) => set({ description: e.target.value })}
          />
        </Field>
        <Field label={t('adminComfy.modalityLabel')}>
          <select
            className="select"
            aria-label={t('adminComfy.modalityLabel')}
            value={draft.modality}
            onChange={(e) => set({ modality: e.target.value })}
          >
            <option value="image">{t('adminComfy.modality.image')}</option>
            <option value="video">{t('adminComfy.modality.video')}</option>
            <option value="audio">{t('adminComfy.modality.audio')}</option>
          </select>
        </Field>
        <Field label={t('adminComfy.workflowLabel')} hint={t('adminComfy.workflowHint')} required>
          <textarea
            className="textarea mono"
            aria-label={t('adminComfy.workflowLabel')}
            rows={10}
            value={draft.workflow}
            onChange={(e) => set({ workflow: e.target.value })}
            placeholder='{"3": {"class_type": "KSampler", "inputs": {…}}, …}'
          />
        </Field>
        <div className="row">
          <button type="button" className="btn" onClick={suggest} disabled={check.isPending || !draft.workflow.trim()}>
            {t('adminComfy.suggest')}
          </button>
          <button type="button" className="btn" onClick={runCheck} disabled={check.isPending || !draft.workflow.trim()}>
            {t('adminComfy.check')}
          </button>
        </div>

        <h4>{t('adminComfy.mappingTitle')}</h4>
        <p className="small muted">{t('adminComfy.mappingIntro')}</p>
        <table className="table">
          <thead>
            <tr>
              <th scope="col">{t('adminComfy.colParam')}</th>
              <th scope="col">{t('adminComfy.colInputs')}</th>
            </tr>
          </thead>
          <tbody>
            {params.map((p) => (
              <tr key={p}>
                <th scope="row">
                  <code>{p}</code>
                </th>
                <td>
                  <input
                    className="input mono"
                    aria-label={t('adminComfy.paramInput', { name: p })}
                    value={draft.params[p] ?? ''}
                    onChange={(e) => set({ params: { ...draft.params, [p]: e.target.value } })}
                    placeholder={p === 'prompt' ? '6.inputs.text' : ''}
                  />
                </td>
              </tr>
            ))}
          </tbody>
        </table>
        <Field label={t('adminComfy.outputsLabel')} hint={t('adminComfy.outputsHint')} required>
          <input
            className="input mono"
            aria-label={t('adminComfy.outputsLabel')}
            value={draft.outputs}
            onChange={(e) => set({ outputs: e.target.value })}
            placeholder="9"
          />
        </Field>

        <h4>{t('adminComfy.defaultsTitle')}</h4>
        <div className="grid grid-tiles">
          {DEFAULT_FIELDS.map((k) => (
            <Field key={k} label={k}>
              <input
                className="input"
                aria-label={t('adminComfy.defaultInput', { name: k })}
                inputMode="decimal"
                value={draft.defaults[k] ?? ''}
                onChange={(e) => set({ defaults: { ...draft.defaults, [k]: e.target.value } })}
              />
            </Field>
          ))}
        </div>
        <Field label="negative_prompt">
          <input
            className="input"
            aria-label={t('adminComfy.defaultInput', { name: 'negative_prompt' })}
            value={draft.defaults.negative_prompt ?? ''}
            onChange={(e) => set({ defaults: { ...draft.defaults, negative_prompt: e.target.value } })}
          />
        </Field>

        <h4>{t('adminComfy.limitsTitle')}</h4>
        <p className="small muted">{t('adminComfy.limitsIntro')}</p>
        <div className="grid grid-tiles">
          {LIMIT_FIELDS.map((k) => (
            <Field key={k} label={k}>
              <input
                className="input"
                aria-label={t('adminComfy.limitInput', { name: k })}
                inputMode="decimal"
                value={draft.limits[k] ?? ''}
                onChange={(e) => set({ limits: { ...draft.limits, [k]: e.target.value } })}
              />
            </Field>
          ))}
        </div>

        <label className="switch">
          <input type="checkbox" checked={draft.allowUnsafe} onChange={(e) => set({ allowUnsafe: e.target.checked })} />
          <span>{t('adminComfy.allowUnsafe')}</span>
        </label>
        <p className="small muted">{t('adminComfy.allowUnsafeHint')}</p>

        {report ? <ReportView report={report} /> : null}
        {saveError ? (
          <p className="field-error" role="alert">
            {saveError}
          </p>
        ) : null}

        <div className="row">
          <button
            type="button"
            className="btn btn-primary"
            onClick={() => save.mutate(draft)}
            disabled={save.isPending || !draft.name.trim() || !draft.workflow.trim()}
          >
            {save.isPending ? t('tables.saving') : t('adminComfy.save')}
          </button>
          <button
            type="button"
            className="btn"
            onClick={() => {
              setDraft(null);
              setReport(null);
              setSaveError('');
            }}
          >
            {t('common.cancel')}
          </button>
        </div>
      </section>
    );
  }

  return (
    <section aria-label={t('adminComfy.title')} className="stack">
      <p className="small muted">{t('adminComfy.intro')}</p>
      <EngineStatus status={status.data} loading={status.isLoading} />
      <AsyncSection
        query={list}
        empty={{
          when: (data) => data.workflows.length === 0,
          title: t('adminComfy.emptyTitle'),
          body: t('adminComfy.emptyBody'),
        }}
      >
        {(data) => (
          <table className="table">
            <thead>
              <tr>
                <th scope="col">{t('adminComfy.colName')}</th>
                <th scope="col">{t('adminComfy.colModality')}</th>
                <th scope="col">{t('adminComfy.colModel')}</th>
                <th scope="col">{t('adminComfy.colUpdated')}</th>
                <th scope="col">{t('tables.actions')}</th>
              </tr>
            </thead>
            <tbody>
              {data.workflows.map((w) => (
                <tr key={w.id}>
                  <th scope="row">
                    <code>{w.name}</code> {w.example ? <Badge tone="warning">{t('adminComfy.exampleBadge')}</Badge> : null}{' '}
                    {w.allow_unsafe_nodes ? <Badge tone="danger">{t('adminComfy.unsafeBadge')}</Badge> : null}
                    {w.description ? <div className="small muted">{w.description}</div> : null}
                  </th>
                  <td>{t(`adminComfy.modality.${w.modality}`)}</td>
                  <td>{w.model_status ? <Badge>{w.model_status.replace('_', ' ')}</Badge> : '—'}</td>
                  <td className="small">{formatDateTime(w.updated_at)}</td>
                  <td>
                    <RowActions>
                      <button
                        type="button"
                        className="btn btn-ghost btn-sm"
                        onClick={() => void runTest(w)}
                        disabled={testing !== null}
                      >
                        {testing === w.id ? t('adminComfy.testing') : t('adminComfy.testRun')}
                      </button>
                      <IconButton
                        icon="edit"
                        label={t('adminComfy.edit')}
                        onClick={() => {
                          setDraft(draftFrom(w));
                          setReport(
                            w.warnings.length ? { errors: [], warnings: w.warnings, checked_against_engine: true } : null,
                          );
                        }}
                      />
                      <IconButton
                        icon="delete"
                        label={t('tables.delete')}
                        danger
                        onClick={() => {
                          if (window.confirm(t('adminComfy.deleteConfirm', { name: w.name }))) remove.mutate(w.id);
                        }}
                      />
                    </RowActions>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </AsyncSection>
      {testResult ? <TestResult value={testResult} /> : null}
      <div className="row">
        <button
          type="button"
          className="btn btn-primary"
          onClick={() => {
            setDraft(draftFrom());
            setReport(null);
          }}
        >
          {t('adminComfy.add')}
        </button>
        {(list.data?.starters ?? []).map((s) => (
          <button
            key={s.key}
            type="button"
            className="btn"
            title={`${s.description} ${t('adminComfy.modelFiles')}: ${s.model_files.join(', ')}`}
            onClick={() => addStarter.mutate(s.key)}
            disabled={addStarter.isPending}
          >
            {t('adminComfy.addExample', { name: s.name })}
          </button>
        ))}
      </div>
      <p className="small muted">{t('adminComfy.safetyNote')}</p>
    </section>
  );
}

function EngineStatus({ status, loading }: { status?: StatusResponse; loading: boolean }): ReactNode {
  if (loading || !status) return null;
  if (!status.reachable) {
    return (
      <p className="small" data-testid="comfy-status">
        <Badge tone="danger">{t('adminComfy.unreachable')}</Badge> {status.error}
      </p>
    );
  }
  const gb = (n: number) => (n / 2 ** 30).toFixed(1);
  const devices = (status.devices ?? []).map((d) => `${d.name} (${gb(d.vram_free)}/${gb(d.vram_total)} GB)`).join(', ');
  return (
    <p className="small" data-testid="comfy-status">
      <Badge tone="success">{t('adminComfy.reachable', { version: status.version ?? '' })}</Badge> {devices}{' '}
      {t('adminComfy.queue', { count: status.queue_running ?? 0, total: status.queue_pending ?? 0 })}
    </p>
  );
}

function ReportView({ report }: { report: ComfyReport }): ReactNode {
  const errors = report.errors ?? [];
  const warnings = report.warnings ?? [];
  if (!errors.length && !warnings.length) {
    return <p className="small">{t('adminComfy.checkOk')}</p>;
  }
  return (
    <div className="stack small" data-testid="comfy-report">
      {errors.map((e, i) => (
        <div key={`e${i}`} className="field-error">
          <strong>{e.field}</strong>: {e.message}
        </div>
      ))}
      {warnings.map((w, i) => (
        <div key={`w${i}`} className="muted">
          ⚠ <strong>{w.field}</strong>: {w.message}
        </div>
      ))}
    </div>
  );
}

function TestResult({ value }: { value: { result?: TestResponse; error?: string } }): ReactNode {
  if (value.error) {
    return (
      <p className="field-error" role="alert">
        {value.error}
      </p>
    );
  }
  const r = value.result;
  if (!r) return null;
  const media = r.data_url ?? '';
  return (
    <div className="stack" data-testid="comfy-test-result">
      <p className="small">{t('adminComfy.testDone', { time: (r.elapsed_ms / 1000).toFixed(1) })}</p>
      {media.startsWith('data:image/') ? <img src={media} alt={t('adminComfy.testImageAlt')} style={{ maxWidth: 320 }} /> : null}
      {media.startsWith('data:video/') ? <video src={media} controls style={{ maxWidth: 320 }} /> : null}
      {media.startsWith('data:audio/') ? <audio src={media} controls /> : null}
    </div>
  );
}
