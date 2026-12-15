import { Fragment, useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import { Link } from 'react-router-dom';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { api, ApiError } from '../../lib/api';
import type { Upstream } from '../../lib/types';
import { AsyncSection, Badge, Field, useToast } from '../../components/ui';
import { IconButton, RowActions } from '../../components/IconButton';
import { useUnsavedGuard } from '../../lib/hooks';
import { t, type MessageKey } from '../../lib/i18n';
import {
  IN_MODALITIES,
  OUT_MODALITIES,
  getIn,
  hasContent,
  insertAt,
  isPlaced,
  isSyncOnly,
  itemRelative,
  jsonError,
  mainPlaceholder,
  operationsFor,
  placeProblems,
  placeholdersFor,
  resultTypesFor,
  setIn,
  starterSection,
  TEXT_PARAMS,
  usageUnitsFor,
  type Problem,
  type Section,
  type Template,
} from './customEngineTemplate';
import { CurlImport, ExampleAnswer, ParamPalette, type PathTarget } from './CustomEngineTools';
import { CustomEngineTest } from './CustomEngineTest';
import './custom-engine-models.css';

/** One saved custom engine model, as the admin API returns it. */
export interface CustomEngineModel {
  id: string;
  upstream_id: string;
  name: string;
  display_name: string;
  description: string;
  template: Template;
  operations: string[];
  warnings: string[] | null;
  version: number;
  model_id?: string;
  model_status?: string;
  created_at: string;
  updated_at: string;
}

interface Preset {
  id: string;
  label: string;
  description: string;
  template: Template;
}

interface EngineModels {
  models: string[];
  message: string;
  source?: string;
}

const METHODS = ['POST', 'GET', 'PUT', 'PATCH'];
const CONTENT_TYPES = ['json', 'multipart', 'form'] as const;
const SECRET_HEADER = /authorization|key|token|secret|cookie|^cf-/i;

const opLabel = (op: string) => t(`adminCustomEngine.op.${op}` as MessageKey);
// seconds → usageSeconds, prompt_tokens → usagePromptTokens.
const usageLabel = (unit: string) =>
  t(`adminCustomEngine.usage${unit.replace(/(^|_)(\w)/g, (_m, _s, c: string) => c.toUpperCase())}` as MessageKey);
const USAGE_PLACEHOLDER: Record<string, string> = {
  seconds: '$.duration',
  images: '$.count',
  characters: '$.usage.characters',
  tokens: '$.usage.prompt_tokens',
  prompt_tokens: '$.usage.prompt_tokens',
  completion_tokens: '$.usage.completion_tokens',
};
/** Chat finish values Janus reports, with their labels. */
const FINISH_VALUES = ['stop', 'length', 'content_filter'] as const;
const STREAM_FORMATS = ['none', 'sse', 'ndjson'] as const;
/** Where-the-result label and an example path for each result type. */
const RESULT_WHERE: Record<string, { key: MessageKey; placeholder: string; hint?: MessageKey }> = {
  text: { key: 'adminCustomEngine.resultWhereText', placeholder: '$.text', hint: 'adminCustomEngine.resultWhereTextHint' },
  vectors: { key: 'adminCustomEngine.resultWhereVectors', placeholder: '$.data[*].embedding' },
  scores: { key: 'adminCustomEngine.resultWhereScores', placeholder: '$.results' },
};
const emptyTemplate = (): Template => ({ modalities: { in: ['text'], out: [] }, operations: {} });

const bodyTextOf = (section: Section | undefined) =>
  section?.request.body === undefined ? '' : JSON.stringify(section.request.body, null, 2);

function bodyTextsOf(template: Template): Record<string, string> {
  const out: Record<string, string> = {};
  for (const [op, section] of Object.entries(template.operations ?? {})) out[op] = bodyTextOf(section);
  return out;
}

/** Upstreams → a custom engine upstream → Models. */
export function CustomEngineModels({
  upstream,
  onDirtyChange,
}: {
  upstream: Upstream;
  /**
   * Reports whether the model builder holds unsaved edits, with the model's
   * name, so the surrounding drawer can ask before closing or switching tabs.
   * Pass a stable function (it is an effect dependency).
   */
  onDirtyChange?: (dirty: boolean, modelName: string) => void;
}): ReactNode {
  const base = `/api/v1/admin/upstreams/${upstream.id}/custom-engine`;
  const queryClient = useQueryClient();
  const toast = useToast();
  const [editing, setEditing] = useState<{ model?: CustomEngineModel } | null>(null);
  const [testing, setTesting] = useState<CustomEngineModel | null>(null);

  const list = useQuery({
    queryKey: ['admin', 'custom-engine', upstream.id],
    queryFn: () => api.get<{ models: CustomEngineModel[] }>(`${base}/models`),
  });
  const refresh = () => {
    void queryClient.invalidateQueries({ queryKey: ['admin', 'custom-engine', upstream.id] });
    void queryClient.invalidateQueries({ queryKey: ['admin', 'models'] });
    void queryClient.invalidateQueries({ queryKey: ['admin', 'upstreams'] });
  };
  const remove = useMutation({
    mutationFn: (id: string) => api.del(`${base}/models/${id}`),
    onSuccess: () => {
      toast(t('adminCustomEngine.deletedToast'));
      refresh();
    },
    onError: (error: Error) => toast(error.message, 'danger'),
  });

  if (editing) {
    return (
      <ModelEditor
        key={editing.model?.id ?? 'new'}
        upstream={upstream}
        initial={editing.model}
        onClose={() => setEditing(null)}
        onSaved={refresh}
        onDirtyChange={onDirtyChange}
      />
    );
  }

  return (
    <section aria-label={t('adminCustomEngine.title')} className="stack ce-root">
      <p className="small muted">{t('adminCustomEngine.intro')}</p>
      <AsyncSection
        query={list}
        empty={{
          when: (data) => data.models.length === 0,
          title: t('adminCustomEngine.emptyTitle'),
          body: t('adminCustomEngine.emptyBody'),
        }}
      >
        {(data) => (
          <div className="table-wrap">
            <table className="data ce-list">
              <thead>
                <tr>
                  <th scope="col">{t('adminCustomEngine.colName')}</th>
                  <th scope="col">{t('adminCustomEngine.colOperations')}</th>
                  <th scope="col">{t('adminCustomEngine.colStatus')}</th>
                  <th scope="col">
                    <span className="sr-only">{t('tables.actions')}</span>
                  </th>
                </tr>
              </thead>
              <tbody>
                {data.models.map((m) => (
                  <tr key={m.id}>
                    <th scope="row">
                      <code>{m.name}</code>
                      {m.display_name ? <div className="small">{m.display_name}</div> : null}
                      <div className="small muted">{t('adminCustomEngine.versionShort', { version: m.version })}</div>
                    </th>
                    <td>
                      <div className="row wrap">
                        {m.operations.map((op) => (
                          <Badge key={op} tone="info">
                            {opLabel(op)}
                          </Badge>
                        ))}
                      </div>
                    </td>
                    <td>
                      <div className="row wrap">
                        {m.model_status ? <Badge>{m.model_status.replace('_', ' ')}</Badge> : null}
                        {m.warnings?.length ? (
                          <Badge tone="warning" title={m.warnings.join('\n')}>
                            {t('adminCustomEngine.warningsCount', { count: m.warnings.length })}
                          </Badge>
                        ) : null}
                      </div>
                    </td>
                    <td>
                      <RowActions>
                        <button type="button" className="btn btn-ghost btn-sm" onClick={() => setTesting(m)}>
                          {t('adminCustomEngine.test')}
                        </button>
                        <IconButton
                          icon="edit"
                          label={t('adminCustomEngine.editNamed', { name: m.name })}
                          onClick={() => setEditing({ model: m })}
                        />
                        <IconButton
                          icon="delete"
                          label={t('adminCustomEngine.deleteNamed', { name: m.name })}
                          danger
                          onClick={() => {
                            if (window.confirm(t('adminCustomEngine.deleteConfirm', { name: m.name }))) remove.mutate(m.id);
                          }}
                        />
                      </RowActions>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </AsyncSection>
      {testing ? (
        <div className="card stack ce-card">
          <div className="row-between">
            <h3>{t('adminCustomEngine.testTitle', { name: testing.name })}</h3>
            <button type="button" className="btn btn-sm" onClick={() => setTesting(null)}>
              {t('adminCustomEngine.closeTest')}
            </button>
          </div>
          <CustomEngineTest
            upstreamId={upstream.id}
            modelId={testing.id}
            modelName={testing.name}
            template={testing.template}
            operations={testing.operations}
            onEdit={() => {
              setEditing({ model: testing });
              setTesting(null);
            }}
          />
        </div>
      ) : null}
      <div className="row wrap">
        <button type="button" className="btn btn-primary" onClick={() => setEditing({})}>
          {t('adminCustomEngine.add')}
        </button>
      </div>
    </section>
  );
}

interface EditorState {
  name: string;
  displayName: string;
  description: string;
  template: Template;
}

function stateOf(model?: CustomEngineModel): EditorState {
  return {
    name: model?.name ?? '',
    displayName: model?.display_name ?? '',
    description: model?.description ?? '',
    template: model ? structuredClone(model.template) : emptyTemplate(),
  };
}

/** Whether the server error carries per-field problems. */
function problemsOf(error: unknown): Problem[] {
  if (error instanceof ApiError) {
    const payload = error.payload as unknown as { problems?: Problem[]; param?: string };
    if (payload.problems?.length) return payload.problems;
    return [{ where: payload.param === 'name' ? 'name' : '', message: error.message }];
  }
  return [{ where: '', message: (error as Error).message }];
}

function ModelEditor({
  upstream,
  initial,
  onClose,
  onSaved,
  onDirtyChange,
}: {
  upstream: Upstream;
  initial?: CustomEngineModel;
  onClose: () => void;
  onSaved: () => void;
  onDirtyChange?: (dirty: boolean, modelName: string) => void;
}): ReactNode {
  const base = `/api/v1/admin/upstreams/${upstream.id}/custom-engine`;
  const toast = useToast();
  const [saved, setSaved] = useState<CustomEngineModel | undefined>(initial);
  const [state, setState] = useState<EditorState>(() => stateOf(initial));
  const [baseline, setBaseline] = useState(() => JSON.stringify(stateOf(initial)));
  const [bodyTexts, setBodyTexts] = useState<Record<string, string>>(() => bodyTextsOf(state.template));
  const [selectedOp, setSelectedOp] = useState<string>(() => Object.keys(state.template.operations ?? {})[0] ?? '');
  const [problems, setProblems] = useState<Problem[]>([]);
  const [savedNote, setSavedNote] = useState<{ warnings: string[] } | null>(null);
  const [view, setView] = useState<'form' | 'json'>('form');
  const [jsonText, setJsonText] = useState('');
  const [jsonProblem, setJsonProblem] = useState('');
  const [presetId, setPresetId] = useState('');
  const [pathTarget, setPathTarget] = useState<PathTarget>('response.result.path');
  const [transform, setTransform] = useState('');
  const [showTest, setShowTest] = useState(false);
  // The body or path field the palette inserts into (its caret survives the tap on a chip).
  const focusRef = useRef<{ op: string; field: 'body' | 'path'; el: HTMLTextAreaElement | HTMLInputElement } | null>(null);
  const bodyRefs = useRef<Record<string, HTMLTextAreaElement | null>>({});

  const engineModels = useQuery({
    queryKey: ['admin', 'custom-engine', upstream.id, 'engine-models'],
    queryFn: () => api.get<EngineModels>(`${base}/engine-models`),
    staleTime: 60_000,
  });
  const presets = useQuery({
    queryKey: ['admin', 'custom-engine', 'presets'],
    queryFn: () => api.get<Preset[]>('/api/v1/admin/custom-engine/presets'),
    staleTime: 5 * 60_000,
  });

  const { template } = state;
  const ops = operationsFor(template.modalities.in, template.modalities.out);
  const sectionOps = Object.keys(template.operations ?? {});
  const onlyOp = sectionOps.length === 1 ? sectionOps[0] : undefined;
  const bodyProblems = Object.fromEntries(sectionOps.map((op) => [op, jsonError(bodyTexts[op] ?? '')]));
  const anyBodyProblem = Object.values(bodyProblems).some(Boolean);
  const dirty = JSON.stringify(state) !== baseline || view === 'json';
  useUnsavedGuard(dirty);
  const dirtyName = state.name.trim() || initial?.name || '';
  useEffect(() => {
    onDirtyChange?.(dirty, dirtyName);
    return () => onDirtyChange?.(false, '');
  }, [dirty, dirtyName, onDirtyChange]);
  const placed = useMemo(() => placeProblems(problems), [problems]);
  const onlyOpProblems = onlyOp ? Object.values(placed.byOp[onlyOp] ?? {}).flat().length : 0;

  const setTemplate = (next: Template, resetBodies = false) => {
    setState((s) => ({ ...s, template: next }));
    if (resetBodies) setBodyTexts(bodyTextsOf(next));
  };
  const setSection = (op: string, section: Section) =>
    setState((s) => ({ ...s, template: { ...s.template, operations: { ...s.template.operations, [op]: section } } }));
  const patchSection = (op: string, path: string, value: unknown) => {
    const current = template.operations[op];
    if (current) setSection(op, setIn(current, path, value));
  };

  const setBodyText = (op: string, text: string) => {
    setBodyTexts((b) => ({ ...b, [op]: text }));
    if (!jsonError(text)) {
      const current = template.operations[op];
      if (current) setSection(op, setIn(current, 'request.body', text.trim() ? JSON.parse(text) : undefined));
    }
  };

  // Checking or clearing a modality adds starter sections for new operations
  // and asks before dropping a section that holds work.
  const toggleModality = (side: 'in' | 'out', value: string, on: boolean) => {
    const list = template.modalities[side];
    const nextList = on ? [...list, value] : list.filter((v) => v !== value);
    const modalities = { ...template.modalities, [side]: nextList };
    const nextOps = operationsFor(modalities.in, modalities.out).supported;
    const operations = { ...template.operations };
    for (const op of Object.keys(operations)) {
      if (nextOps.includes(op as never)) continue;
      if (hasContent(operations[op], op) && !window.confirm(t('adminCustomEngine.removeSectionConfirm', { name: opLabel(op) }))) {
        return;
      }
      delete operations[op];
    }
    for (const op of nextOps) if (!operations[op]) operations[op] = starterSection(op);
    setTemplate({ ...template, modalities, operations }, true);
    if (!operations[selectedOp]) setSelectedOp(nextOps[0] ?? '');
  };

  const applyPreset = (id: string) => {
    setPresetId(id);
    const preset = presets.data?.find((p) => p.id === id);
    if (!preset) return;
    if (Object.keys(template.operations).length && !window.confirm(t('adminCustomEngine.presetConfirm'))) {
      setPresetId('');
      return;
    }
    const next = structuredClone(preset.template);
    next.operations ??= {};
    setTemplate(next, true);
    setSelectedOp(Object.keys(next.operations)[0] ?? '');
  };

  const openJson = () => {
    if (anyBodyProblem) return;
    setJsonText(JSON.stringify(template, null, 2));
    setJsonProblem('');
    setView('json');
  };
  const editJson = (text: string) => {
    setJsonText(text);
    const err = jsonError(text);
    setJsonProblem(err);
    if (!err && text.trim()) {
      const parsed = JSON.parse(text) as Template;
      if (parsed && typeof parsed === 'object' && parsed.modalities && typeof parsed.operations === 'object') {
        setTemplate(parsed, true);
      }
    }
  };
  const closeJson = () => {
    const err = jsonError(jsonText);
    if (err) {
      setJsonProblem(err);
      return;
    }
    const parsed = JSON.parse(jsonText) as Template;
    if (!parsed || typeof parsed !== 'object' || !parsed.modalities || typeof parsed.operations !== 'object') {
      setJsonProblem(t('adminCustomEngine.jsonShape'));
      return;
    }
    parsed.modalities.in ??= [];
    parsed.modalities.out ??= [];
    setTemplate(parsed, true);
    if (!parsed.operations[selectedOp]) setSelectedOp(Object.keys(parsed.operations)[0] ?? '');
    setView('form');
  };

  // Palette: insert {{name}} at the caret of the last focused body or path
  // field of this operation (the body when none was focused).
  const insertPlaceholder = (op: string, name: string) => {
    const focus = focusRef.current?.op === op ? focusRef.current : null;
    const el = focus?.el ?? bodyRefs.current[op] ?? null;
    const field = focus?.field ?? 'body';
    const section = template.operations[op];
    if (!section) return;
    const value = field === 'body' ? (bodyTexts[op] ?? '') : section.request.path;
    const start = el?.selectionStart ?? value.length;
    const end = el?.selectionEnd ?? start;
    const next = insertAt(value, start, end, name, transform, field === 'body');
    if (field === 'body') setBodyText(op, next.value);
    else patchSection(op, 'request.path', next.value);
    requestAnimationFrame(() => {
      if (!el) return;
      el.focus();
      el.setSelectionRange(next.caret, next.caret);
    });
  };

  const save = useMutation({
    mutationFn: () => {
      const payload = {
        name: state.name.trim(),
        display_name: state.displayName.trim(),
        description: state.description,
        template,
      };
      return saved
        ? api.put<{ model: CustomEngineModel }>(`${base}/models/${saved.id}`, payload)
        : api.post<{ model: CustomEngineModel }>(`${base}/models`, payload);
    },
    onSuccess: (res) => {
      setSaved(res.model);
      setProblems([]);
      setSavedNote({ warnings: res.model.warnings ?? [] });
      setBaseline(JSON.stringify(state));
      toast(t('adminCustomEngine.savedToast'));
      onSaved();
    },
    onError: (error: unknown) => {
      setSavedNote(null);
      setProblems(problemsOf(error));
    },
  });

  const close = () => {
    if (dirty && !window.confirm(t('adminCustomEngine.discardConfirm'))) return;
    onClose();
  };

  const nameProblems = placed.top.filter((p) => p.where === 'name');
  const topProblems = placed.top.filter((p) => p.where !== 'name');
  const section = template.operations[selectedOp];
  const engineList = engineModels.data?.models ?? [];

  return (
    <section aria-label={t('adminCustomEngine.editorTitle')} className="stack ce-root ce-editor">
      <div className="row-between">
        <h3>{saved ? t('adminCustomEngine.editTitle', { name: saved.name }) : t('adminCustomEngine.newTitle')}</h3>
        <button type="button" className="btn btn-sm" onClick={close}>
          {t('adminCustomEngine.backToList')}
        </button>
      </div>

      {topProblems.length ? <ProblemList problems={topProblems} /> : null}
      {savedNote ? (
        <div className="ce-note" role="status">
          <p>
            {t('adminCustomEngine.savedNote')} <Link to="/admin/models">{t('adminCustomEngine.modelsLink')}</Link>
          </p>
          {savedNote.warnings.length ? (
            <ul className="small ce-warnings">
              {savedNote.warnings.map((w) => (
                <li key={w}>⚠ {w}</li>
              ))}
            </ul>
          ) : null}
        </div>
      ) : null}

      <div className="ce-grid">
        <Field
          label={t('adminCustomEngine.nameLabel')}
          hint={
            engineList.length
              ? t('adminCustomEngine.nameHintPicker')
              : engineModels.data?.message || t('adminCustomEngine.nameHint')
          }
          error={nameProblems[0]?.message}
          required
        >
          <input
            className="input mono"
            aria-label={t('adminCustomEngine.nameLabel')}
            list={`ce-engine-models-${upstream.id}`}
            value={state.name}
            onChange={(e) => setState((s) => ({ ...s, name: e.target.value }))}
            placeholder="flux-schnell"
          />
        </Field>
        <datalist id={`ce-engine-models-${upstream.id}`}>
          {engineList.map((m) => (
            <option key={m} value={m} />
          ))}
        </datalist>
        <Field label={t('adminCustomEngine.displayNameLabel')}>
          <input
            className="input"
            aria-label={t('adminCustomEngine.displayNameLabel')}
            value={state.displayName}
            onChange={(e) => setState((s) => ({ ...s, displayName: e.target.value }))}
          />
        </Field>
      </div>
      <Field label={t('adminCustomEngine.descriptionLabel')}>
        <input
          className="input"
          aria-label={t('adminCustomEngine.descriptionLabel')}
          value={state.description}
          onChange={(e) => setState((s) => ({ ...s, description: e.target.value }))}
        />
      </Field>
      <Field label={t('adminCustomEngine.startFrom')} hint={presets.data?.find((p) => p.id === presetId)?.description}>
        <select
          className="select"
          aria-label={t('adminCustomEngine.startFrom')}
          value={presetId}
          onChange={(e) => applyPreset(e.target.value)}
        >
          <option value="">{t('adminCustomEngine.startBlank')}</option>
          {(presets.data ?? []).map((p) => (
            <option key={p.id} value={p.id}>
              {p.label}
            </option>
          ))}
        </select>
      </Field>

      <div className="row wrap" role="group" aria-label={t('adminCustomEngine.viewLabel')}>
        <button
          type="button"
          className={view === 'form' ? 'btn btn-sm btn-primary' : 'btn btn-sm'}
          aria-pressed={view === 'form'}
          onClick={() => (view === 'json' ? closeJson() : undefined)}
        >
          {t('adminCustomEngine.viewForm')}
        </button>
        <button
          type="button"
          className={view === 'json' ? 'btn btn-sm btn-primary' : 'btn btn-sm'}
          aria-pressed={view === 'json'}
          onClick={() => (view === 'form' ? openJson() : undefined)}
          disabled={view === 'form' && anyBodyProblem}
          title={anyBodyProblem ? t('adminCustomEngine.fixBodyFirst') : undefined}
        >
          {t('adminCustomEngine.viewJson')}
        </button>
      </div>

      {view === 'json' ? (
        <Field label={t('adminCustomEngine.jsonLabel')} hint={t('adminCustomEngine.jsonHint')} error={jsonProblem || undefined}>
          <textarea
            className="textarea mono ce-code"
            aria-label={t('adminCustomEngine.jsonLabel')}
            rows={20}
            spellCheck={false}
            value={jsonText}
            onChange={(e) => editJson(e.target.value)}
          />
        </Field>
      ) : (
        <>
          <fieldset className="ce-fieldset">
            <legend>{t('adminCustomEngine.modalitiesTitle')}</legend>
            <p className="small muted">{t('adminCustomEngine.modalitiesIntro')}</p>
            <div className="ce-grid">
              <ModalityGroup
                label={t('adminCustomEngine.goesIn')}
                values={IN_MODALITIES}
                checked={template.modalities.in}
                onToggle={(v, on) => toggleModality('in', v, on)}
              />
              <ModalityGroup
                label={t('adminCustomEngine.comesOut')}
                values={OUT_MODALITIES}
                checked={template.modalities.out}
                onToggle={(v, on) => toggleModality('out', v, on)}
              />
            </div>
            <div className="row wrap" aria-label={t('adminCustomEngine.operationsMade')} data-testid="ce-operations">
              <span className="small">{t('adminCustomEngine.operationsMade')}:</span>
              {ops.supported.map((op) => (
                <Badge key={op} tone="info">
                  {opLabel(op)}
                </Badge>
              ))}
              {ops.comingSoon.map((op) => (
                <Badge key={op} tone="neutral" title={t('adminCustomEngine.comingSoonHint')}>
                  {t('adminCustomEngine.comingSoon', { name: opLabel(op) })}
                </Badge>
              ))}
              {!ops.supported.length && !ops.comingSoon.length ? (
                <span className="small muted">{t('adminCustomEngine.noOperations')}</span>
              ) : null}
            </div>
            {ops.comingSoon.length && !ops.supported.length ? (
              <p className="small muted">{t('adminCustomEngine.comingSoonHint')}</p>
            ) : null}
          </fieldset>

          {onlyOp ? (
            // One kind of work: a heading, not a lone tab that looks like a second copy of the chip above.
            <h3>
              {t('adminCustomEngine.sectionHeading', { name: opLabel(onlyOp) })}
              {onlyOpProblems ? ` (${t('adminCustomEngine.problemsCount', { count: onlyOpProblems })})` : ''}
            </h3>
          ) : null}
          {sectionOps.length > 1 ? (
            <div className="row wrap" role="tablist" aria-label={t('adminCustomEngine.sectionsLabel')}>
              {sectionOps.map((op) => {
                const count = Object.values(placed.byOp[op] ?? {}).flat().length;
                return (
                  <button
                    key={op}
                    type="button"
                    role="tab"
                    aria-selected={selectedOp === op}
                    className={selectedOp === op ? 'btn btn-sm btn-primary' : 'btn btn-sm'}
                    onClick={() => setSelectedOp(op)}
                  >
                    {opLabel(op)}
                    {count ? ` (${t('adminCustomEngine.problemsCount', { count })})` : ''}
                  </button>
                );
              })}
            </div>
          ) : null}

          {section ? (
            <SectionEditor
              key={selectedOp}
              op={selectedOp}
              inputs={template.modalities.in}
              section={section}
              bodyText={bodyTexts[selectedOp] ?? ''}
              bodyProblem={bodyProblems[selectedOp] ?? ''}
              problems={placed.byOp[selectedOp] ?? {}}
              transform={transform}
              onTransform={setTransform}
              pathTarget={pathTarget}
              onPathTarget={setPathTarget}
              onPatch={(path, value) => patchSection(selectedOp, path, value)}
              onSection={(next) => {
                setSection(selectedOp, next);
                setBodyTexts((b) => ({ ...b, [selectedOp]: bodyTextOf(next) }));
              }}
              onBodyText={(text) => setBodyText(selectedOp, text)}
              onInsert={(name) => insertPlaceholder(selectedOp, name)}
              bodyRef={(el) => {
                bodyRefs.current[selectedOp] = el;
              }}
              onFocusField={(field, el) => {
                focusRef.current = { op: selectedOp, field, el };
              }}
            />
          ) : null}
        </>
      )}

      {anyBodyProblem ? <p className="field-error">{t('adminCustomEngine.fixBodyFirst')}</p> : null}
      <div className="row wrap ce-actions">
        <button
          type="button"
          className="btn btn-primary"
          onClick={() => save.mutate()}
          disabled={save.isPending || !state.name.trim() || anyBodyProblem || (view === 'json' && Boolean(jsonProblem))}
        >
          {save.isPending ? t('tables.saving') : t('adminCustomEngine.save')}
        </button>
        <button type="button" className="btn" onClick={() => setShowTest((v) => !v)} aria-expanded={showTest}>
          {t('adminCustomEngine.test')}
        </button>
        <button type="button" className="btn" onClick={close}>
          {t('common.cancel')}
        </button>
      </div>
      {showTest ? (
        <div className="card stack ce-card">
          <h4>{t('adminCustomEngine.testSectionTitle')}</h4>
          <CustomEngineTest
            upstreamId={upstream.id}
            modelId={saved && !dirty ? saved.id : undefined}
            modelName={state.name.trim()}
            template={template}
            operations={sectionOps}
            initialOperation={selectedOp}
            onEdit={(op) => {
              if (view === 'json') closeJson();
              if (op && template.operations[op]) setSelectedOp(op);
              bodyRefs.current[op ?? selectedOp]?.focus();
            }}
          />
        </div>
      ) : null}
    </section>
  );
}

function ModalityGroup({
  label,
  values,
  checked,
  onToggle,
}: {
  label: string;
  values: readonly string[];
  checked: string[];
  onToggle: (value: string, on: boolean) => void;
}): ReactNode {
  return (
    <fieldset className="ce-fieldset ce-checks">
      <legend>{label}</legend>
      {values.map((v) => (
        <label key={v} className="ce-check">
          <input
            type="checkbox"
            checked={checked.includes(v)}
            onChange={(e) => onToggle(v, e.target.checked)}
            aria-label={`${label}: ${t(`adminCustomEngine.modality.${v}` as MessageKey)}`}
          />
          <span>{t(`adminCustomEngine.modality.${v}` as MessageKey)}</span>
        </label>
      ))}
    </fieldset>
  );
}

export function ProblemList({ problems }: { problems: Problem[] }): ReactNode {
  if (!problems.length) return null;
  return (
    <ul className="ce-problems" role="alert">
      {problems.map((p, i) => (
        <li key={i} className="field-error">
          {p.where ? <code>{p.where}</code> : null} {p.message}
        </li>
      ))}
    </ul>
  );
}

function SectionEditor({
  op,
  inputs,
  section,
  bodyText,
  bodyProblem,
  problems,
  transform,
  onTransform,
  pathTarget,
  onPathTarget,
  onPatch,
  onSection,
  onBodyText,
  onInsert,
  bodyRef,
  onFocusField,
}: {
  op: string;
  inputs: string[];
  section: Section;
  bodyText: string;
  bodyProblem: string;
  problems: Record<string, Problem[]>;
  transform: string;
  onTransform: (v: string) => void;
  pathTarget: PathTarget;
  onPathTarget: (v: PathTarget) => void;
  onPatch: (path: string, value: unknown) => void;
  onSection: (s: Section) => void;
  onBodyText: (text: string) => void;
  onInsert: (name: string) => void;
  bodyRef: (el: HTMLTextAreaElement | null) => void;
  onFocusField: (field: 'body' | 'path', el: HTMLTextAreaElement | HTMLInputElement) => void;
}): ReactNode {
  const syncOnly = isSyncOnly(op);
  const isJob = !syncOnly && section.response.mode === 'job';
  const units = usageUnitsFor(op);
  const many = op === 'image' || op === 'image_edit';
  const job = section.response.job;
  const chat = op === 'chat';
  const params = placeholdersFor(op, inputs);
  const oneOfPlaced = params.some((p) => p.oneOf && isPlaced(section, p.name));
  const streams = section.stream?.format === 'sse' || section.stream?.format === 'ndjson';
  const headers = Object.entries(section.request.headers ?? {});
  const str = (path: string) => {
    const v = getIn(section, path);
    return v == null ? '' : String(v);
  };
  const resultType = str('response.result.type') || resultTypesFor(op)[0] || 'raw';
  const resultLabel = chat
    ? t('adminCustomEngine.resultWhereReply')
    : RESULT_WHERE[resultType]
      ? t(RESULT_WHERE[resultType].key)
      : t('adminCustomEngine.resultWhere');
  // A text input bound to one dotted key of the section.
  const text = (path: string, label: string, opts: { hint?: string; placeholder?: string; pathField?: boolean } = {}) => (
    <Field label={label} hint={opts.hint}>
      <input
        className={opts.pathField ? 'input mono' : 'input'}
        aria-label={label}
        value={str(path)}
        placeholder={opts.placeholder}
        onChange={(e) => onPatch(path, e.target.value)}
        onFocus={opts.pathField ? () => onPathTarget(path as PathTarget) : undefined}
        data-active={opts.pathField && pathTarget === path ? 'true' : undefined}
      />
    </Field>
  );
  const num = (path: string, label: string) => (
    <Field label={label}>
      <input
        className="input"
        aria-label={label}
        inputMode="decimal"
        value={str(path)}
        onChange={(e) => onPatch(path, e.target.value === '' ? '' : Number(e.target.value))}
      />
    </Field>
  );
  const list = (path: string, label: string, placeholder: string) => (
    <Field label={label} hint={t('adminCustomEngine.commaHint')}>
      <input
        className="input mono"
        aria-label={label}
        value={((getIn(section, path) as string[] | undefined) ?? []).join(', ')}
        placeholder={placeholder}
        onChange={(e) =>
          onPatch(
            path,
            e.target.value
              .split(',')
              .map((s) => s.trim())
              .filter(Boolean),
          )
        }
      />
    </Field>
  );
  const resultTypes = resultTypesFor(op);
  const resultFields = (prefix: string) => {
    const type = str(`${prefix}.type`) || resultTypes[0] || 'raw';
    const where = RESULT_WHERE[type];
    return (
      <div className="ce-grid">
        <Field label={t('adminCustomEngine.resultType')}>
          <select
            className="select"
            aria-label={t('adminCustomEngine.resultType')}
            value={type}
            onChange={(e) => onPatch(`${prefix}.type`, e.target.value)}
          >
            {(resultTypes.includes(type) ? resultTypes : [...resultTypes, type]).map((rt) => (
              <option key={rt} value={rt}>
                {t(`adminCustomEngine.resultTypes.${rt}` as MessageKey)}
              </option>
            ))}
          </select>
        </Field>
        {type !== 'raw'
          ? text(
              `${prefix}.path`,
              chat ? t('adminCustomEngine.resultWhereReply') : where ? t(where.key) : t('adminCustomEngine.resultWhere'),
              {
                placeholder: where?.placeholder ?? '$.video',
                hint: where?.hint ? t(where.hint) : undefined,
                pathField: true,
              },
            )
          : null}
        {type === 'scores' ? (
          <>
            {text(`${prefix}.index`, t('adminCustomEngine.scoreIndex'), {
              placeholder: '$.index',
              hint: t('adminCustomEngine.scoreIndexHint'),
              pathField: true,
            })}
            {text(`${prefix}.score`, t('adminCustomEngine.scoreScore'), {
              placeholder: '$.score',
              hint: t('adminCustomEngine.scoreScoreHint'),
              pathField: true,
            })}
          </>
        ) : null}
      </div>
    );
  };
  const callFields = (path: string, label: string, placeholder: string) => (
    <div className="ce-call">
      <Field label={t('adminCustomEngine.callMethod', { name: label })}>
        <select
          className="select"
          aria-label={t('adminCustomEngine.callMethod', { name: label })}
          value={str(`${path}.method`) || 'GET'}
          onChange={(e) => onPatch(`${path}.method`, e.target.value)}
        >
          {['GET', 'POST', 'DELETE'].map((m) => (
            <option key={m}>{m}</option>
          ))}
        </select>
      </Field>
      {text(`${path}.path`, t('adminCustomEngine.callPath', { name: label }), {
        placeholder,
        hint: t('adminCustomEngine.jobIdHint', { name: '{{job_id}}' }),
      })}
    </div>
  );
  const optionalCall = (key: 'fetch' | 'cancel', label: string, placeholder: string) => (
    <>
      <label className="ce-check">
        <input
          type="checkbox"
          checked={Boolean(job?.[key])}
          onChange={(e) => onPatch(`response.job.${key}`, e.target.checked ? { method: 'GET', path: '' } : '')}
        />
        <span>{label}</span>
      </label>
      {job?.[key] ? callFields(`response.job.${key}`, label, placeholder) : null}
    </>
  );

  const setMode = (mode: 'sync' | 'job') => {
    if (mode === 'job') {
      onSection({
        ...section,
        response: {
          ...section.response,
          mode: 'job',
          job: section.response.job ?? {
            id: '$.id',
            poll: { method: 'GET', path: '/jobs/{{job_id}}' },
            status: '$.status',
            done: ['completed'],
            failed: ['failed'],
            result: { type: 'url', path: '' },
          },
        },
      });
    } else {
      const { job: _job, ...rest } = section.response;
      onSection({ ...section, response: { ...rest, mode: 'sync' } });
    }
  };

  const setParam = (name: string, key: string, value: unknown) => {
    const next = setIn(section.params ?? {}, `${name}.${key}`, value === false ? '' : value);
    if (next[name] && Object.keys(next[name]).length === 0) delete next[name];
    onSection({ ...section, params: Object.keys(next).length ? next : undefined });
  };

  const pathTargets: { key: PathTarget; label: string }[] = isJob
    ? [
        { key: 'response.job.id', label: t('adminCustomEngine.jobId') },
        { key: 'response.job.status', label: t('adminCustomEngine.jobStatus') },
        { key: 'response.job.progress', label: t('adminCustomEngine.jobProgress') },
        { key: 'response.job.error', label: t('adminCustomEngine.jobError') },
        { key: 'response.job.result.path', label: t('adminCustomEngine.resultWhere') },
        ...units.map((u) => ({ key: `usage.${u}` as PathTarget, label: usageLabel(u) })),
      ]
    : [
        { key: 'response.result.path', label: resultLabel },
        ...(chat ? [{ key: 'response.finish' as PathTarget, label: t('adminCustomEngine.finishWhere') }] : []),
        ...(resultType === 'scores'
          ? [
              { key: 'response.result.index' as PathTarget, label: t('adminCustomEngine.scoreIndex') },
              { key: 'response.result.score' as PathTarget, label: t('adminCustomEngine.scoreScore') },
            ]
          : []),
        ...(many ? [{ key: 'response.result_many' as PathTarget, label: t('adminCustomEngine.resultMany') }] : []),
        { key: 'response.error', label: t('adminCustomEngine.errorWhere') },
        ...units.map((u) => ({ key: `usage.${u}` as PathTarget, label: usageLabel(u) })),
        ...(chat && streams
          ? [
              { key: 'stream.delta' as PathTarget, label: t('adminCustomEngine.streamDelta') },
              { key: 'stream.finish' as PathTarget, label: t('adminCustomEngine.streamFinish') },
              { key: 'stream.done_path' as PathTarget, label: t('adminCustomEngine.streamDonePath') },
              ...units.map((u) => ({ key: `stream.usage.${u}` as PathTarget, label: streamUsageLabel(u) })),
              { key: 'stream.error' as PathTarget, label: t('adminCustomEngine.streamError') },
            ]
          : []),
      ];

  return (
    <div className="stack ce-section" role="tabpanel" aria-label={opLabel(op)}>
      <ProblemList problems={problems.section ?? []} />
      <CurlImport op={op} onApply={onSection} section={section} />

      <fieldset className="ce-fieldset stack">
        <legend>{t('adminCustomEngine.requestTitle')}</legend>
        <ProblemList problems={problems.request ?? []} />
        <div className="ce-call">
          <Field label={t('adminCustomEngine.method')}>
            <select
              className="select"
              aria-label={t('adminCustomEngine.method')}
              value={section.request.method || 'POST'}
              onChange={(e) => onPatch('request.method', e.target.value)}
            >
              {METHODS.map((m) => (
                <option key={m}>{m}</option>
              ))}
            </select>
          </Field>
          <Field label={t('adminCustomEngine.path')} hint={t('adminCustomEngine.pathHint')}>
            <input
              className="input mono"
              aria-label={t('adminCustomEngine.path')}
              value={section.request.path}
              placeholder="/v1/generate"
              onChange={(e) => onPatch('request.path', e.target.value)}
              onFocus={(e) => onFocusField('path', e.currentTarget)}
              onDragOver={(e) => e.preventDefault()}
              onDrop={(e) => {
                const name = e.dataTransfer.getData('application/x-janus-placeholder');
                if (!name) return;
                e.preventDefault();
                onFocusField('path', e.currentTarget);
                onInsert(name);
              }}
            />
          </Field>
        </div>
        <Field label={t('adminCustomEngine.contentType')}>
          <select
            className="select"
            aria-label={t('adminCustomEngine.contentType')}
            value={section.request.content_type || 'json'}
            onChange={(e) => onPatch('request.content_type', e.target.value)}
          >
            {CONTENT_TYPES.map((ct) => (
              <option key={ct} value={ct}>
                {t(`adminCustomEngine.contentTypes.${ct}` as MessageKey)}
              </option>
            ))}
          </select>
        </Field>

        <div className="stack">
          <span className="field-label">{t('adminCustomEngine.headers')}</span>
          {headers.map(([key, value], i) => (
            <div key={i} className="stack">
              <div className="ce-header-row">
                <input
                  className="input mono"
                  aria-label={t('adminCustomEngine.headerName')}
                  value={key}
                  onChange={(e) => {
                    const entries = headers.map(([k, v], j) => (j === i ? [e.target.value, v] : [k, v]));
                    onPatch('request.headers', Object.fromEntries(entries));
                  }}
                />
                <input
                  className="input mono"
                  aria-label={t('adminCustomEngine.headerValue')}
                  value={value}
                  onChange={(e) => onPatch('request.headers', { ...section.request.headers, [key]: e.target.value })}
                />
                <IconButton
                  icon="delete"
                  label={t('adminCustomEngine.removeHeader', { name: key })}
                  onClick={() => {
                    const next = { ...section.request.headers };
                    delete next[key];
                    onPatch('request.headers', Object.keys(next).length ? next : '');
                  }}
                />
              </div>
              {SECRET_HEADER.test(key) ? <p className="field-error small">{t('adminCustomEngine.secretHeader')}</p> : null}
            </div>
          ))}
          <div>
            <button
              type="button"
              className="btn btn-sm"
              onClick={() => onPatch('request.headers', { ...section.request.headers, '': '' })}
              disabled={headers.some(([k]) => k === '')}
            >
              {t('adminCustomEngine.addHeader')}
            </button>
          </div>
          <p className="small muted">{t('adminCustomEngine.headersHint')}</p>
        </div>

        <ParamPalette
          op={op}
          inputs={inputs}
          section={section}
          transform={transform}
          onTransform={onTransform}
          onInsert={onInsert}
        />
        <Field
          label={t('adminCustomEngine.body')}
          hint={t('adminCustomEngine.bodyHint', { name: `{{${mainPlaceholder(op)}}}` })}
          error={bodyProblem || undefined}
        >
          <textarea
            ref={bodyRef}
            className="textarea mono ce-code"
            aria-label={t('adminCustomEngine.body')}
            rows={10}
            spellCheck={false}
            value={bodyText}
            onChange={(e) => onBodyText(e.target.value)}
            onFocus={(e) => onFocusField('body', e.currentTarget)}
          />
        </Field>
        {op === 'image_edit' || op === 'video' || op === 'transcribe' || section.request.files ? (
          <FilesEditor op={op} section={section} onPatch={onPatch} />
        ) : null}
        {chat && isPlaced(section, 'prompt_text') ? (
          <Field label={t('adminCustomEngine.chatFormat')} hint={t('adminCustomEngine.chatFormatHint')}>
            <select
              className="select"
              aria-label={t('adminCustomEngine.chatFormat')}
              value={section.chat_format || 'plain'}
              onChange={(e) => onPatch('chat_format', e.target.value === 'plain' ? '' : e.target.value)}
            >
              <option value="plain">{t('adminCustomEngine.chatFormatPlain')}</option>
              <option value="chatml">{t('adminCustomEngine.chatFormatChatml')}</option>
            </select>
          </Field>
        ) : null}
      </fieldset>

      <fieldset className="ce-fieldset stack">
        <legend>{t('adminCustomEngine.answerTitle')}</legend>
        <ProblemList problems={problems.response ?? []} />
        {chat ? null : syncOnly ? (
          <p className="small muted">{t('adminCustomEngine.syncOnlyHint')}</p>
        ) : (
          <div className="row wrap" role="radiogroup" aria-label={t('adminCustomEngine.answerMode')}>
            <label className="ce-check">
              <input type="radio" name={`mode-${op}`} checked={!isJob} onChange={() => setMode('sync')} />
              <span>{t('adminCustomEngine.modeSync')}</span>
            </label>
            <label className="ce-check">
              <input type="radio" name={`mode-${op}`} checked={isJob} onChange={() => setMode('job')} />
              <span>{t('adminCustomEngine.modeJob')}</span>
            </label>
          </div>
        )}
        {!isJob ? (
          <>
            {resultFields('response.result')}
            {many
              ? text('response.result_many', t('adminCustomEngine.resultMany'), {
                  placeholder: '$.images[*].b64',
                  hint: t('adminCustomEngine.resultManyHint'),
                  pathField: true,
                })
              : null}
            {chat ? (
              <>
                {text('response.finish', t('adminCustomEngine.finishWhere'), {
                  placeholder: '$.finish_reason',
                  hint: t('adminCustomEngine.finishWhereHint'),
                  pathField: true,
                })}
                <FinishMapEditor section={section} onPatch={onPatch} />
              </>
            ) : null}
            {text('response.error', t('adminCustomEngine.errorWhere'), { placeholder: '$.detail', pathField: true })}
          </>
        ) : (
          <>
            <div className="ce-grid">
              {text('response.job.id', t('adminCustomEngine.jobId'), { placeholder: '$.job_id', pathField: true })}
              {text('response.job.status', t('adminCustomEngine.jobStatus'), { placeholder: '$.status', pathField: true })}
            </div>
            {callFields('response.job.poll', t('adminCustomEngine.pollCall'), '/jobs/{{job_id}}')}
            <div className="ce-grid">
              {list('response.job.done', t('adminCustomEngine.doneValues'), 'completed, succeeded')}
              {list('response.job.failed', t('adminCustomEngine.failedValues'), 'failed, error')}
              {text('response.job.progress', t('adminCustomEngine.jobProgress'), { placeholder: '$.progress', pathField: true })}
              {text('response.job.error', t('adminCustomEngine.jobError'), { placeholder: '$.error', pathField: true })}
            </div>
            {optionalCall('fetch', t('adminCustomEngine.fetchCall'), '/jobs/{{job_id}}/content')}
            {resultFields('response.job.result')}
            {optionalCall('cancel', t('adminCustomEngine.cancelCall'), '/jobs/{{job_id}}/cancel')}
            {num('response.job.poll_seconds', t('adminCustomEngine.pollSeconds'))}
          </>
        )}
        <ExampleAnswer
          hint={chat ? t('adminCustomEngine.exampleHintChat') : undefined}
          targets={pathTargets}
          active={pathTarget}
          onActive={onPathTarget}
          onPick={(p) =>
            onPatch(
              pathTarget,
              pathTarget === 'response.result.index' || pathTarget === 'response.result.score' ? itemRelative(p) : p,
            )
          }
        />
      </fieldset>

      <fieldset className="ce-fieldset stack">
        <legend>{t('adminCustomEngine.usageTitle')}</legend>
        <ProblemList problems={problems.usage ?? []} />
        <p className="small muted">{t(chat ? 'adminCustomEngine.usageIntroChat' : 'adminCustomEngine.usageIntro')}</p>
        <div className="ce-grid">
          {units.map((u) => (
            <Fragment key={u}>
              {text(`usage.${u}`, usageLabel(u), { placeholder: USAGE_PLACEHOLDER[u], pathField: true })}
            </Fragment>
          ))}
        </div>
      </fieldset>

      {chat ? (
        <StreamEditor
          section={section}
          units={units}
          problems={problems.stream ?? []}
          pathTarget={pathTarget}
          onPathTarget={onPathTarget}
          onPatch={onPatch}
        />
      ) : null}

      <fieldset className="ce-fieldset stack">
        <legend>{t('adminCustomEngine.limitsTitle')}</legend>
        <ProblemList problems={problems.limits ?? []} />
        <div className="ce-grid">
          {!syncOnly ? num('limits.size_multiple', t('adminCustomEngine.limits.size_multiple')) : null}
          {many ? num('limits.max_n', t('adminCustomEngine.limits.max_n')) : null}
          {op === 'speech' || op === 'embed' || op === 'rerank'
            ? num('limits.max_input_chars', t('adminCustomEngine.limits.max_input_chars'))
            : null}
          {op === 'video' ? text('limits.frames_rule', t('adminCustomEngine.limits.frames_rule'), { placeholder: '4k+1' }) : null}
          {op === 'video' ? num('limits.max_frames', t('adminCustomEngine.limits.max_frames')) : null}
          {op === 'video' ? num('limits.default_fps', t('adminCustomEngine.limits.default_fps')) : null}
          {num('limits.timeout_seconds', t('adminCustomEngine.limits.timeout_seconds'))}
        </div>
        {op === 'embed' ? (
          <label className="ce-check">
            <input
              type="checkbox"
              checked={section.limits?.one_input_per_call === true}
              onChange={(e) => onPatch('limits.one_input_per_call', e.target.checked ? true : '')}
            />
            <span>{t('adminCustomEngine.limits.one_input_per_call')}</span>
          </label>
        ) : null}
        {op === 'embed' ? <p className="small muted">{t('adminCustomEngine.oneInputHint')}</p> : null}
      </fieldset>

      <fieldset className="ce-fieldset stack">
        <legend>{t('adminCustomEngine.paramsTitle')}</legend>
        <ProblemList problems={problems.params ?? []} />
        <p className="small muted">{t('adminCustomEngine.paramsIntro')}</p>
        <div className="stack ce-params">
          {params.map((p) => {
            const spec = section.params?.[p.name] ?? {};
            const isOn = isPlaced(section, p.name);
            return (
              <div key={p.name} className="ce-param" data-testid={`ce-param-${p.name}`}>
                <div className="row wrap">
                  <code>{p.name}</code>
                  {isOn ? (
                    <Badge tone="success">{t('adminCustomEngine.placed')}</Badge>
                  ) : (
                    <Badge tone={p.required || (p.oneOf && !oneOfPlaced) ? 'danger' : 'neutral'}>
                      {t('adminCustomEngine.notPlaced')}
                    </Badge>
                  )}
                  {p.oneOf ? <span className="small muted">{t('adminCustomEngine.oneOfRequired')}</span> : null}
                </div>
                <div className="ce-param-grid">
                  <label className="ce-check">
                    <input
                      type="checkbox"
                      checked={p.required || Boolean(spec.required)}
                      disabled={p.required}
                      onChange={(e) => setParam(p.name, 'required', e.target.checked)}
                      aria-label={t('adminCustomEngine.paramRequired', { name: p.name })}
                    />
                    <span>{t('adminCustomEngine.required')}</span>
                  </label>
                  <input
                    className="input"
                    aria-label={t('adminCustomEngine.paramDefault', { name: p.name })}
                    placeholder={t('adminCustomEngine.default')}
                    value={spec.default == null ? '' : String(spec.default)}
                    onChange={(e) => {
                      const v = e.target.value;
                      setParam(
                        p.name,
                        'default',
                        v !== '' && !Number.isNaN(Number(v)) && !TEXT_PARAMS.includes(p.name) ? Number(v) : v,
                      );
                    }}
                  />
                  <input
                    className="input"
                    inputMode="decimal"
                    aria-label={t('adminCustomEngine.paramMin', { name: p.name })}
                    placeholder={t('adminCustomEngine.min')}
                    value={spec.min ?? ''}
                    onChange={(e) => setParam(p.name, 'min', e.target.value === '' ? '' : Number(e.target.value))}
                  />
                  <input
                    className="input"
                    inputMode="decimal"
                    aria-label={t('adminCustomEngine.paramMax', { name: p.name })}
                    placeholder={t('adminCustomEngine.max')}
                    value={spec.max ?? ''}
                    onChange={(e) => setParam(p.name, 'max', e.target.value === '' ? '' : Number(e.target.value))}
                  />
                  <select
                    className="select"
                    aria-label={t('adminCustomEngine.paramUnmapped', { name: p.name })}
                    value={spec.unmapped || 'ignore'}
                    onChange={(e) => setParam(p.name, 'unmapped', e.target.value === 'ignore' ? '' : e.target.value)}
                  >
                    <option value="ignore">{t('adminCustomEngine.unmappedIgnore')}</option>
                    <option value="refuse">{t('adminCustomEngine.unmappedRefuse')}</option>
                  </select>
                </div>
              </div>
            );
          })}
        </div>
      </fieldset>
    </div>
  );
}

/** Where input files (image and mask, or the audio file) go. */
function FilesEditor({
  op,
  section,
  onPatch,
}: {
  op: string;
  section: Section;
  onPatch: (path: string, value: unknown) => void;
}): ReactNode {
  const files = section.request.files ?? {};
  const standard = op === 'transcribe' ? ['file'] : op === 'video' ? ['image'] : ['image', 'mask'];
  const names = [...new Set([...standard, ...Object.keys(files)])];
  return (
    <div className="stack">
      <span className="field-label">{t('adminCustomEngine.filesTitle')}</span>
      <p className="small muted">{t(op === 'transcribe' ? 'adminCustomEngine.filesHintAudio' : 'adminCustomEngine.filesHint')}</p>
      {names.map((name) => (
        <div key={name} className="ce-call">
          <Field label={t('adminCustomEngine.fileField', { name })}>
            <input
              className="input mono"
              aria-label={t('adminCustomEngine.fileField', { name })}
              value={files[name]?.field ?? ''}
              onChange={(e) => {
                const next = { ...files };
                if (e.target.value) next[name] = { ...next[name], field: e.target.value };
                else delete next[name];
                onPatch('request.files', Object.keys(next).length ? next : '');
              }}
            />
          </Field>
          <Field label={t('adminCustomEngine.fileAs', { name })}>
            <select
              className="select"
              aria-label={t('adminCustomEngine.fileAs', { name })}
              value={files[name]?.as ?? ''}
              disabled={!files[name]}
              onChange={(e) => onPatch(`request.files.${name}.as`, e.target.value)}
            >
              <option value="">{t('adminCustomEngine.fileAsDefault')}</option>
              <option value="base64">base64</option>
              <option value="data_url">{t('adminCustomEngine.resultTypes.data_url')}</option>
              <option value="part">{t('adminCustomEngine.fileAsPart')}</option>
            </select>
          </Field>
        </div>
      ))}
    </div>
  );
}

const streamUsageLabel = (unit: string) =>
  t(unit === 'prompt_tokens' ? 'adminCustomEngine.streamUsagePrompt' : 'adminCustomEngine.streamUsageReply');

/** Engine finish values mapped to what Janus reports (stop, too long, blocked). */
function FinishMapEditor({ section, onPatch }: { section: Section; onPatch: (path: string, value: unknown) => void }): ReactNode {
  const rows = Object.entries(section.response.finish_map ?? {});
  const write = (entries: [string, string][]) =>
    onPatch('response.finish_map', entries.length ? Object.fromEntries(entries) : '');
  return (
    <div className="stack" data-testid="ce-finish-map">
      <span className="field-label">{t('adminCustomEngine.finishMapTitle')}</span>
      <p className="small muted">{t('adminCustomEngine.finishMapHint')}</p>
      {rows.map(([key, value], i) => (
        <div key={i} className="ce-header-row">
          <input
            className="input mono"
            aria-label={t('adminCustomEngine.finishMapValue')}
            placeholder="eos"
            value={key}
            onChange={(e) => write(rows.map(([k, v], j) => (j === i ? [e.target.value, v] : [k, v])))}
          />
          <select
            className="select"
            aria-label={t('adminCustomEngine.finishMapMeans', { name: key })}
            value={value}
            onChange={(e) => write(rows.map(([k, v], j) => (j === i ? [k, e.target.value] : [k, v])))}
          >
            {FINISH_VALUES.map((f) => (
              <option key={f} value={f}>
                {t(`adminCustomEngine.finishValues.${f}` as MessageKey)}
              </option>
            ))}
          </select>
          <IconButton
            icon="delete"
            label={t('adminCustomEngine.finishMapRemove', { name: key })}
            onClick={() => write(rows.filter((_, j) => j !== i))}
          />
        </div>
      ))}
      <div>
        <button
          type="button"
          className="btn btn-sm"
          disabled={rows.some(([k]) => k === '')}
          onClick={() => write([...rows, ['', 'stop']])}
        >
          {t('adminCustomEngine.finishMapAdd')}
        </button>
      </div>
    </div>
  );
}

/** How the engine streams a chat reply. */
function StreamEditor({
  section,
  units,
  problems,
  pathTarget,
  onPathTarget,
  onPatch,
}: {
  section: Section;
  units: string[];
  problems: Problem[];
  pathTarget: PathTarget;
  onPathTarget: (v: PathTarget) => void;
  onPatch: (path: string, value: unknown) => void;
}): ReactNode {
  const stream = section.stream;
  const format = stream?.format || 'none';
  const streams = format === 'sse' || format === 'ndjson';
  const str = (key: string) => {
    const v = getIn(stream, key);
    return v == null ? '' : String(v);
  };
  const field = (key: string, label: string, opts: { hint?: string; placeholder?: string; path?: boolean } = {}) => (
    <Field label={label} hint={opts.hint}>
      <input
        className={opts.path === false ? 'input' : 'input mono'}
        aria-label={label}
        value={str(key)}
        placeholder={opts.placeholder}
        onChange={(e) => onPatch(`stream.${key}`, e.target.value)}
        onFocus={opts.path === false ? undefined : () => onPathTarget(`stream.${key}` as PathTarget)}
        data-active={opts.path !== false && pathTarget === `stream.${key}` ? 'true' : undefined}
      />
    </Field>
  );
  const setUsage = (unit: string, value: string) => {
    const next = { ...stream?.usage };
    if (value) next[unit] = value;
    else delete next[unit];
    onPatch('stream.usage', Object.keys(next).length ? next : '');
  };
  return (
    <fieldset className="ce-fieldset stack" data-testid="ce-stream">
      <legend>{t('adminCustomEngine.streamTitle')}</legend>
      <ProblemList problems={problems} />
      <p className="small muted">{t('adminCustomEngine.streamIntro')}</p>
      <Field label={t('adminCustomEngine.streamFormat')}>
        <select
          className="select"
          aria-label={t('adminCustomEngine.streamFormat')}
          value={format}
          onChange={(e) => {
            const v = e.target.value;
            onPatch('stream', v === 'none' ? '' : { ...stream, format: v });
          }}
        >
          {STREAM_FORMATS.map((f) => (
            <option key={f} value={f}>
              {t(`adminCustomEngine.streamFormats.${f}` as MessageKey)}
            </option>
          ))}
        </select>
      </Field>
      {streams ? (
        <>
          <div className="ce-grid">
            {field('path', t('adminCustomEngine.streamPath'), {
              placeholder: '/generate_stream',
              hint: t('adminCustomEngine.streamPathHint'),
              path: false,
            })}
            {field('delta', t('adminCustomEngine.streamDelta'), {
              placeholder: format === 'sse' ? '$.choices[0].delta.content' : '$.response',
            })}
          </div>
          <StreamBodyField value={stream?.body} onChange={(v) => onPatch('stream.body', v)} />
          <div className="ce-grid">
            {field('finish', t('adminCustomEngine.streamFinish'), { placeholder: '$.choices[0].finish_reason' })}
            {field('error', t('adminCustomEngine.streamError'), { placeholder: '$.error' })}
          </div>
          <p className="small muted">{t('adminCustomEngine.streamEndHint')}</p>
          <div className="ce-grid">
            {field('done', t('adminCustomEngine.streamDone'), { placeholder: '[DONE]', path: false })}
            {field('done_path', t('adminCustomEngine.streamDonePath'), { placeholder: '$.done' })}
          </div>
          <p className="small muted">{t('adminCustomEngine.streamUsageHint')}</p>
          <div className="ce-grid">
            {units.map((u) => (
              <Field key={u} label={streamUsageLabel(u)}>
                <input
                  className="input mono"
                  aria-label={streamUsageLabel(u)}
                  value={stream?.usage?.[u] ?? ''}
                  placeholder={USAGE_PLACEHOLDER[u]}
                  onChange={(e) => setUsage(u, e.target.value)}
                  onFocus={() => onPathTarget(`stream.usage.${u}` as PathTarget)}
                  data-active={pathTarget === `stream.usage.${u}` ? 'true' : undefined}
                />
              </Field>
            ))}
          </div>
          <label className="ce-check">
            <input
              type="checkbox"
              checked={stream?.always === true}
              onChange={(e) => onPatch('stream.always', e.target.checked ? true : '')}
            />
            <span>{t('adminCustomEngine.streamAlways')}</span>
          </label>
          <p className="small muted">{t('adminCustomEngine.streamAlwaysHint')}</p>
        </>
      ) : null}
    </fieldset>
  );
}

/** Extra body fields for a streamed call, as a small JSON object. */
function StreamBodyField({
  value,
  onChange,
}: {
  value: Record<string, unknown> | undefined;
  onChange: (v: Record<string, unknown> | '') => void;
}): ReactNode {
  const [text, setText] = useState(() => (value ? JSON.stringify(value) : ''));
  let problem = jsonError(text);
  if (!problem && text.trim()) {
    const parsed: unknown = JSON.parse(text);
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) problem = t('adminCustomEngine.streamBodyObject');
  }
  return (
    <Field label={t('adminCustomEngine.streamBody')} hint={t('adminCustomEngine.streamBodyHint')} error={problem || undefined}>
      <textarea
        className="textarea mono ce-code"
        aria-label={t('adminCustomEngine.streamBody')}
        rows={2}
        spellCheck={false}
        placeholder='{"stream": true}'
        value={text}
        onChange={(e) => {
          const next = e.target.value;
          setText(next);
          if (!next.trim()) {
            onChange('');
            return;
          }
          if (jsonError(next)) return;
          const parsed: unknown = JSON.parse(next);
          if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) onChange(parsed as Record<string, unknown>);
        }}
      />
    </Field>
  );
}
