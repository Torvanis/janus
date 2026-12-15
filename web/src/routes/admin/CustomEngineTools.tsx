import { useState, type ReactNode } from 'react';
import { api, ApiError } from '../../lib/api';
import { Field } from '../../components/ui';
import { t, type MessageKey } from '../../lib/i18n';
import {
  childPath,
  isPlaced,
  jsonError,
  placeholderText,
  placeholdersFor,
  TRANSFORMS,
  type Section,
} from './customEngineTemplate';

/** A section field that holds a path into the engine's answer. */
export type PathTarget =
  | 'response.result.path'
  | 'response.result.index'
  | 'response.result.score'
  | 'response.result_many'
  | 'response.error'
  | 'response.job.id'
  | 'response.job.status'
  | 'response.job.progress'
  | 'response.job.error'
  | 'response.job.result.path'
  | 'usage.seconds'
  | 'usage.images'
  | 'usage.characters'
  | 'usage.tokens'
  | 'usage.prompt_tokens'
  | 'usage.completion_tokens'
  | 'response.finish'
  | 'stream.delta'
  | 'stream.finish'
  | 'stream.done_path'
  | 'stream.error'
  | 'stream.usage.prompt_tokens'
  | 'stream.usage.completion_tokens';

/**
 * The operation's standard parameters as chips: drag one onto the body, or
 * tap it to insert at the caret of the last focused body or path field.
 */
export function ParamPalette({
  op,
  inputs,
  section,
  transform,
  onTransform,
  onInsert,
}: {
  op: string;
  /** What goes in (chat offers images only when Image goes in). */
  inputs: string[];
  section: Section;
  transform: string;
  onTransform: (v: string) => void;
  onInsert: (name: string) => void;
}): ReactNode {
  return (
    <div className="stack ce-palette" data-testid="ce-palette">
      <div className="row-between">
        <span className="field-label">{t('adminCustomEngine.paletteTitle')}</span>
        <label className="row small">
          <span>{t('adminCustomEngine.insertAs')}</span>
          <select
            className="select ce-select-sm"
            aria-label={t('adminCustomEngine.insertAs')}
            value={transform}
            onChange={(e) => onTransform(e.target.value)}
          >
            {TRANSFORMS.map((tr) => (
              <option key={tr} value={tr}>
                {t(`adminCustomEngine.transforms.${tr || 'asIs'}` as MessageKey)}
              </option>
            ))}
          </select>
        </label>
      </div>
      <p className="small muted">{t('adminCustomEngine.paletteHint')}</p>
      {op === 'chat' ? <p className="small muted">{t('adminCustomEngine.paletteOneOfHint')}</p> : null}
      <div className="ce-chips">
        {placeholdersFor(op, inputs).map((p) => {
          const placed = isPlaced(section, p.name);
          return (
            <button
              key={p.name}
              type="button"
              className={placed ? 'ce-chip ce-chip-placed' : 'ce-chip'}
              draggable
              aria-label={t(placed ? 'adminCustomEngine.chipPlaced' : 'adminCustomEngine.chipInsert', { name: p.name })}
              // Keep the caret where it is in the field the chip inserts into.
              onMouseDown={(e) => e.preventDefault()}
              onDragStart={(e) => {
                e.dataTransfer.setData('text/plain', placeholderText(p.name, transform, true));
                e.dataTransfer.setData('application/x-janus-placeholder', p.name);
                e.dataTransfer.effectAllowed = 'copy';
              }}
              onClick={() => onInsert(p.name)}
            >
              {placed ? <span aria-hidden="true">✓ </span> : null}
              {p.name}
              {p.required ? <span aria-hidden="true"> *</span> : null}
              {p.oneOf ? <span aria-hidden="true"> †</span> : null}
            </button>
          );
        })}
      </div>
    </div>
  );
}

interface CurlResult {
  section: Section;
  guesses: { where: string; original: unknown; placeholder: string }[] | null;
  warnings: string[] | null;
}

/** "Fill from a curl command": the server reads the command into a section. */
export function CurlImport({ op, section, onApply }: { op: string; section: Section; onApply: (s: Section) => void }): ReactNode {
  const [open, setOpen] = useState(false);
  const [curl, setCurl] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [result, setResult] = useState<CurlResult | null>(null);

  const run = async () => {
    setBusy(true);
    setError('');
    setResult(null);
    try {
      const res = await api.post<CurlResult>('/api/v1/admin/custom-engine/import-curl', { curl, operation: op });
      const imported = res.section;
      onApply({
        ...section,
        request: imported.request,
        params: imported.params ? { ...section.params, ...imported.params } : section.params,
        ...(imported.usage ? { usage: imported.usage } : {}),
      });
      setResult(res);
    } catch (e) {
      setError(e instanceof ApiError || e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="stack">
      <div>
        <button type="button" className="btn btn-sm" aria-expanded={open} onClick={() => setOpen((v) => !v)}>
          {t('adminCustomEngine.curlOpen')}
        </button>
      </div>
      {open ? (
        <div className="stack ce-subpanel">
          <Field label={t('adminCustomEngine.curlLabel')} hint={t('adminCustomEngine.curlHint')} error={error || undefined}>
            <textarea
              className="textarea mono ce-code"
              aria-label={t('adminCustomEngine.curlLabel')}
              rows={5}
              spellCheck={false}
              value={curl}
              placeholder={
                'curl -X POST http://engine:8000/generate -H "Content-Type: application/json" -d \'{"prompt": "a cat on a sofa"}\''
              }
              onChange={(e) => setCurl(e.target.value)}
            />
          </Field>
          <div className="row wrap">
            <button type="button" className="btn btn-primary btn-sm" disabled={busy || !curl.trim()} onClick={() => void run()}>
              {busy ? t('adminCustomEngine.curlReading') : t('adminCustomEngine.curlApply')}
            </button>
          </div>
          {result ? (
            <div className="stack small" role="status" data-testid="ce-curl-result">
              <p>{t('adminCustomEngine.curlApplied')}</p>
              {(result.guesses ?? []).length ? (
                <ul>
                  {(result.guesses ?? []).map((g, i) => (
                    <li key={i}>
                      {t('adminCustomEngine.curlGuess', {
                        value: typeof g.original === 'string' ? `"${g.original}"` : JSON.stringify(g.original),
                        name: `{{${g.placeholder}}}`,
                      })}
                    </li>
                  ))}
                </ul>
              ) : (
                <p className="muted">{t('adminCustomEngine.curlNoGuesses')}</p>
              )}
              {(result.warnings ?? []).map((w) => (
                <p key={w} className="ce-warning">
                  ⚠ {w}
                </p>
              ))}
            </div>
          ) : null}
        </div>
      ) : null}
    </div>
  );
}

/**
 * "Paste an example answer": the answer as a tree; tapping a value fills the
 * selected path field with its path.
 */
export function ExampleAnswer({
  targets,
  active,
  onActive,
  onPick,
  hint,
}: {
  targets: { key: PathTarget; label: string }[];
  active: PathTarget;
  onActive: (k: PathTarget) => void;
  onPick: (path: string) => void;
  /** Replaces the default hint (chat explains pasting one stream event). */
  hint?: string;
}): ReactNode {
  const [open, setOpen] = useState(false);
  const [text, setText] = useState('');
  const [picked, setPicked] = useState('');
  // One server-sent event line reads as its JSON payload.
  const json = eventPayload(text);
  const err = jsonError(json);
  const parsed: unknown = json.trim() && !err ? JSON.parse(json) : undefined;
  const target = targets.some((tg) => tg.key === active) ? active : targets[0]?.key;
  const pick = (path: string) => {
    if (!target) return;
    if (target !== active) onActive(target);
    onPick(path);
    setPicked(path);
  };
  return (
    <div className="stack">
      <div>
        <button type="button" className="btn btn-sm" aria-expanded={open} onClick={() => setOpen((v) => !v)}>
          {t('adminCustomEngine.exampleOpen')}
        </button>
      </div>
      {open ? (
        <div className="stack ce-subpanel">
          <Field
            label={t('adminCustomEngine.exampleLabel')}
            hint={hint ?? t('adminCustomEngine.exampleHint')}
            error={err || undefined}
          >
            <textarea
              className="textarea mono ce-code"
              aria-label={t('adminCustomEngine.exampleLabel')}
              rows={5}
              spellCheck={false}
              value={text}
              placeholder='{"status": "completed", "output": {"url": "…"}}'
              onChange={(e) => setText(e.target.value)}
            />
          </Field>
          <Field label={t('adminCustomEngine.exampleTarget')}>
            <select
              className="select"
              aria-label={t('adminCustomEngine.exampleTarget')}
              value={target}
              onChange={(e) => onActive(e.target.value as PathTarget)}
            >
              {targets.map((tg) => (
                <option key={tg.key} value={tg.key}>
                  {tg.label}
                </option>
              ))}
            </select>
          </Field>
          {parsed !== undefined ? (
            <ul className="ce-tree" data-testid="ce-answer-tree">
              <TreeNode label="$" value={parsed} path="$" onPick={pick} />
            </ul>
          ) : null}
          {picked ? (
            <p className="small" role="status">
              {t('adminCustomEngine.examplePicked', { value: picked })}
            </p>
          ) : null}
        </div>
      ) : null}
    </div>
  );
}

function TreeNode({
  label,
  value,
  path,
  onPick,
}: {
  label: string;
  value: unknown;
  path: string;
  onPick: (path: string) => void;
}): ReactNode {
  const isObject = value !== null && typeof value === 'object';
  const preview = isObject ? (Array.isArray(value) ? `[${value.length}]` : '{…}') : shortValue(value);
  const entries: [string | number, unknown][] = isObject
    ? Array.isArray(value)
      ? value.slice(0, 50).map((v, i) => [i, v])
      : Object.entries(value as Record<string, unknown>).slice(0, 200)
    : [];
  return (
    <li className="ce-tree-node">
      <button
        type="button"
        className="ce-tree-pick"
        onClick={() => onPick(path)}
        aria-label={t('adminCustomEngine.examplePick', { value: path })}
      >
        <span className="ce-tree-key">{label}</span>: <span className="ce-tree-value">{preview}</span>
      </button>
      {entries.length ? (
        <ul>
          {entries.map(([k, v]) => (
            <TreeNode key={String(k)} label={String(k)} value={v} path={childPath(path, k)} onPick={onPick} />
          ))}
        </ul>
      ) : null}
    </li>
  );
}

/** The JSON in a pasted answer: a "data: {…}" stream line becomes its payload. */
function eventPayload(text: string): string {
  const m = /^\s*data:\s?([\s\S]*)$/.exec(text);
  return m ? (m[1] ?? '') : text;
}

function shortValue(v: unknown): string {
  const s = JSON.stringify(v) ?? String(v);
  return s.length > 60 ? `${s.slice(0, 57)}…` : s;
}
