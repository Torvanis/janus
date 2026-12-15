import { useEffect, useRef, useState, type ReactNode } from 'react';
import { api } from '../../lib/api';
import { Field } from '../../components/ui';
import { t, type MessageKey } from '../../lib/i18n';
import type { Template } from './customEngineTemplate';

/** What the gateway reports after sending one test request to the engine. */
export interface TestReport {
  operation: string;
  request: { method: string; path: string; content_type: string; headers: string[] | null; body: unknown };
  status: number;
  raw_content_type: string;
  raw_response: string;
  duration_ms: number;
  /** How many engine calls the test made (embeddings sent one text per call). */
  calls?: number;
  normalized?: {
    kind: 'image' | 'video' | 'audio' | 'text' | 'vectors' | 'scores' | 'chat';
    media?: { content_type: string; bytes: number; preview_data_url?: string; note?: string }[] | null;
    text?: string;
    count?: number;
    dims?: number;
    first?: number[];
    scores?: { index: number; score: number }[];
    job?: {
      engine_job_id: string;
      polls: number;
      final_state: string;
      last_poll_response?: string;
      usage_seconds?: number;
    };
    usage?: Record<string, number>;
    /** Chat: what Janus reports as the finish reason, and what the engine said. */
    finish?: string;
    finish_raw?: string;
    /** Chat: the streamed call, when the template streams. */
    stream?: {
      status?: number;
      content_type?: string;
      text?: string;
      finish?: string;
      finish_raw?: string;
      usage?: Record<string, number>;
      events?: number;
      first_events?: string[];
      done?: boolean;
    };
  };
  errors: string[] | null;
}

/**
 * Sends one small request to the engine (never billed) and shows what went
 * out, what came back and what Janus would return.
 */
export function CustomEngineTest({
  upstreamId,
  modelId,
  modelName,
  template,
  operations,
  initialOperation,
  onEdit,
}: {
  upstreamId: string;
  /** Set when the saved model is what is tested; otherwise the template is sent as it stands. */
  modelId?: string;
  modelName: string;
  template: Template;
  operations: string[];
  initialOperation?: string;
  onEdit: (op?: string) => void;
}): ReactNode {
  const [operation, setOperation] = useState(
    initialOperation && operations.includes(initialOperation) ? initialOperation : operations[0],
  );
  const [prompt, setPrompt] = useState('');
  const [size, setSize] = useState('');
  const [seconds, setSeconds] = useState('');
  const [input, setInput] = useState('');
  const [texts, setTexts] = useState('');
  const [query, setQuery] = useState('');
  const [documents, setDocuments] = useState('');
  const [message, setMessage] = useState('');
  const [audio, setAudio] = useState<{ name: string; dataUrl: string } | null>(null);
  const [running, setRunning] = useState(false);
  const [elapsed, setElapsed] = useState(0);
  const [report, setReport] = useState<TestReport | null>(null);
  const [error, setError] = useState('');
  const started = useRef(0);

  useEffect(() => {
    if (!running) return undefined;
    const timer = window.setInterval(() => setElapsed(Math.round((Date.now() - started.current) / 1000)), 1000);
    return () => window.clearInterval(timer);
  }, [running]);

  if (!operations.length) {
    return <p className="small muted">{t('adminCustomEngine.testNoOperations')}</p>;
  }
  const op = operation ?? operations[0];
  const media = op === 'image' || op === 'image_edit' || op === 'video';

  const pickAudio = (file: File | undefined) => {
    if (!file) {
      setAudio(null);
      return;
    }
    const reader = new FileReader();
    reader.onload = () => setAudio({ name: file.name, dataUrl: String(reader.result) });
    reader.readAsDataURL(file);
  };

  const run = async () => {
    const inputs: Record<string, string | number | string[]> = {};
    const lines = (v: string) =>
      v
        .split('\n')
        .map((l) => l.trim())
        .filter(Boolean);
    if (media) {
      if (prompt.trim()) inputs.prompt = prompt.trim();
      if (size.trim()) inputs.size = size.trim();
      if (seconds.trim() && op === 'video') inputs.seconds = Number(seconds);
    }
    if (op === 'speech' && input.trim()) inputs.input = input.trim();
    if (op === 'embed' && lines(texts).length) inputs.texts = lines(texts);
    if (op === 'rerank') {
      if (query.trim()) inputs.query = query.trim();
      if (lines(documents).length) inputs.documents = lines(documents);
    }
    if (op === 'transcribe' && audio) inputs.file = audio.dataUrl;
    if (op === 'chat' && message.trim()) inputs.prompt = message.trim();
    setRunning(true);
    setElapsed(0);
    started.current = Date.now();
    setReport(null);
    setError('');
    try {
      const base = `/api/v1/admin/upstreams/${upstreamId}/custom-engine`;
      const res = modelId
        ? await api.post<TestReport>(`${base}/models/${modelId}/test`, { operation: op, inputs })
        : await api.post<TestReport>(`${base}/test`, { template, operation: op, model_name: modelName, inputs });
      setReport(res);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setRunning(false);
    }
  };

  const failed = Boolean(error) || Boolean(report?.errors?.length);

  return (
    <div className="stack ce-test" data-testid="ce-test">
      <p className="small muted">{modelId ? t('adminCustomEngine.testSaved') : t('adminCustomEngine.testUnsaved')}</p>
      <div className="ce-grid">
        {operations.length > 1 ? (
          <Field label={t('adminCustomEngine.testOperation')}>
            <select
              className="select"
              aria-label={t('adminCustomEngine.testOperation')}
              value={op}
              onChange={(e) => setOperation(e.target.value)}
            >
              {operations.map((o) => (
                <option key={o} value={o}>
                  {t(`adminCustomEngine.op.${o}` as MessageKey)}
                </option>
              ))}
            </select>
          </Field>
        ) : null}
        {media ? (
          <>
            <Field label={t('adminCustomEngine.testPrompt')} hint={t('adminCustomEngine.testPromptHint')}>
              <input
                className="input"
                aria-label={t('adminCustomEngine.testPrompt')}
                value={prompt}
                onChange={(e) => setPrompt(e.target.value)}
              />
            </Field>
            <Field label={t('adminCustomEngine.testSize')}>
              <input
                className="input"
                aria-label={t('adminCustomEngine.testSize')}
                placeholder="512x512"
                value={size}
                onChange={(e) => setSize(e.target.value)}
              />
            </Field>
          </>
        ) : null}
        {op === 'speech' ? (
          <Field label={t('adminCustomEngine.testInput')} hint={t('adminCustomEngine.testInputHint')}>
            <input
              className="input"
              aria-label={t('adminCustomEngine.testInput')}
              value={input}
              onChange={(e) => setInput(e.target.value)}
            />
          </Field>
        ) : null}
        {op === 'embed' ? (
          <Field label={t('adminCustomEngine.testTexts')} hint={t('adminCustomEngine.testTextsHint')}>
            <textarea
              className="textarea"
              aria-label={t('adminCustomEngine.testTexts')}
              rows={3}
              value={texts}
              onChange={(e) => setTexts(e.target.value)}
            />
          </Field>
        ) : null}
        {op === 'rerank' ? (
          <>
            <Field label={t('adminCustomEngine.testQuery')} hint={t('adminCustomEngine.testQueryHint')}>
              <input
                className="input"
                aria-label={t('adminCustomEngine.testQuery')}
                value={query}
                onChange={(e) => setQuery(e.target.value)}
              />
            </Field>
            <Field label={t('adminCustomEngine.testDocuments')} hint={t('adminCustomEngine.testDocumentsHint')}>
              <textarea
                className="textarea"
                aria-label={t('adminCustomEngine.testDocuments')}
                rows={3}
                value={documents}
                onChange={(e) => setDocuments(e.target.value)}
              />
            </Field>
          </>
        ) : null}
        {op === 'chat' ? (
          <Field label={t('adminCustomEngine.testMessage')} hint={t('adminCustomEngine.testMessageHint')}>
            <textarea
              className="textarea"
              aria-label={t('adminCustomEngine.testMessage')}
              rows={2}
              value={message}
              onChange={(e) => setMessage(e.target.value)}
            />
          </Field>
        ) : null}
        {op === 'transcribe' ? (
          <Field
            label={t('adminCustomEngine.testAudio')}
            hint={audio ? t('adminCustomEngine.testAudioChosen', { name: audio.name }) : t('adminCustomEngine.testAudioHint')}
          >
            <input
              className="input ce-file"
              type="file"
              accept="audio/*"
              aria-label={t('adminCustomEngine.testAudio')}
              onChange={(e) => pickAudio(e.target.files?.[0])}
            />
          </Field>
        ) : null}
        {op === 'video' ? (
          <Field label={t('adminCustomEngine.testSeconds')}>
            <input
              className="input"
              inputMode="decimal"
              aria-label={t('adminCustomEngine.testSeconds')}
              placeholder="2"
              value={seconds}
              onChange={(e) => setSeconds(e.target.value)}
            />
          </Field>
        ) : null}
      </div>
      <div className="row wrap">
        <button type="button" className="btn btn-primary" disabled={running} onClick={() => void run()}>
          {report || error ? t('adminCustomEngine.testAgain') : t('adminCustomEngine.testRun')}
        </button>
      </div>
      {running ? (
        <p className="small" role="status" aria-live="polite">
          {t('adminCustomEngine.testWaiting', { time: elapsed })}
          <br />
          <span className="muted">{t('adminCustomEngine.testWaitingHint')}</span>
        </p>
      ) : null}
      {error ? (
        <div className="ce-errors" role="alert">
          <p className="field-error">{error}</p>
        </div>
      ) : null}
      {report ? <ReportView report={report} /> : null}
      {failed && !running ? (
        <div className="row wrap">
          <button type="button" className="btn" onClick={() => onEdit(op)}>
            {t('adminCustomEngine.testEdit')}
          </button>
          <button type="button" className="btn btn-primary" onClick={() => void run()}>
            {t('adminCustomEngine.testAgain')}
          </button>
        </div>
      ) : null}
    </div>
  );
}

function ReportView({ report }: { report: TestReport }): ReactNode {
  const n = report.normalized;
  const errors = report.errors ?? [];
  const body = typeof report.request.body === 'string' ? report.request.body : JSON.stringify(report.request.body, null, 2);
  return (
    <div className="stack ce-report" data-testid="ce-test-report">
      {errors.length ? (
        <div className="ce-errors" role="alert">
          <p className="field-error">{t('adminCustomEngine.testErrorsIntro')}</p>
          <ul>
            {errors.map((e) => (
              <li key={e} className="field-error">
                {e}
              </li>
            ))}
          </ul>
        </div>
      ) : (
        <p className="ce-ok">{t('adminCustomEngine.testOk')}</p>
      )}

      <h5>{t('adminCustomEngine.testReturns')}</h5>
      {n?.kind === 'chat' ? (
        <ChatReport n={n} />
      ) : n?.kind === 'text' ? (
        n.text ? (
          <pre className="ce-pre" data-testid="ce-test-text">
            {n.text}
          </pre>
        ) : (
          <p className="small muted">{t('adminCustomEngine.testEmptyText')}</p>
        )
      ) : n?.kind === 'vectors' ? (
        <dl className="ce-dl small" data-testid="ce-test-vectors">
          <dt>{t('adminCustomEngine.testVectors')}</dt>
          <dd>{n.count ?? 0}</dd>
          <dt>{t('adminCustomEngine.testDims')}</dt>
          <dd>{n.dims ?? 0}</dd>
          <dt>{t('adminCustomEngine.testFirst')}</dt>
          <dd>
            <code className="ce-wrap">{(n.first ?? []).map((v) => Number(v.toFixed(6))).join(', ')}</code>
          </dd>
        </dl>
      ) : n?.kind === 'scores' ? (
        n.scores?.length ? (
          <div className="table-wrap">
            <table className="data ce-scores" data-testid="ce-test-scores">
              <caption className="small muted">{t('adminCustomEngine.testScoresCaption')}</caption>
              <thead>
                <tr>
                  <th scope="col">{t('adminCustomEngine.testScoreIndex')}</th>
                  <th scope="col">{t('adminCustomEngine.testScore')}</th>
                </tr>
              </thead>
              <tbody>
                {[...n.scores]
                  .sort((a, b) => b.score - a.score)
                  .map((sc) => (
                    <tr key={sc.index}>
                      <td>{sc.index}</td>
                      <td>{Number(sc.score.toFixed(6))}</td>
                    </tr>
                  ))}
              </tbody>
            </table>
          </div>
        ) : (
          <p className="small muted">{t('adminCustomEngine.testNoMedia')}</p>
        )
      ) : n?.media?.length ? (
        <div className="ce-media">
          {n.media.map((m, i) =>
            m.preview_data_url && m.content_type.startsWith('image/') ? (
              <img key={i} src={m.preview_data_url} alt={t('adminCustomEngine.testImageAlt', { count: i + 1 })} />
            ) : m.preview_data_url && m.content_type.startsWith('video/') ? (
              <video
                key={i}
                src={m.preview_data_url}
                controls
                aria-label={t('adminCustomEngine.testVideoAlt', { count: i + 1 })}
              />
            ) : m.preview_data_url && m.content_type.startsWith('audio/') ? (
              <div key={i} className="stack">
                <audio src={m.preview_data_url} controls aria-label={t('adminCustomEngine.testAudioAlt', { count: i + 1 })} />
                <p className="small">
                  {m.content_type} · {t('adminCustomEngine.testBytes', { count: m.bytes })}
                </p>
              </div>
            ) : (
              <p key={i} className="small">
                {m.content_type} · {t('adminCustomEngine.testBytes', { count: m.bytes })}
                {m.note ? ` — ${m.note}` : ''}
              </p>
            ),
          )}
        </div>
      ) : (
        <p className="small muted">{t('adminCustomEngine.testNoMedia')}</p>
      )}
      {n?.job ? (
        <dl className="ce-dl small">
          <dt>{t('adminCustomEngine.testJobId')}</dt>
          <dd>
            <code>{n.job.engine_job_id}</code>
          </dd>
          <dt>{t('adminCustomEngine.testJobPolls')}</dt>
          <dd>{n.job.polls}</dd>
          <dt>{t('adminCustomEngine.testJobState')}</dt>
          <dd>{n.job.final_state}</dd>
          {n.job.usage_seconds != null ? (
            <>
              <dt>{t('adminCustomEngine.usageSeconds')}</dt>
              <dd>{n.job.usage_seconds}</dd>
            </>
          ) : null}
        </dl>
      ) : null}
      {report.calls && report.calls > 1 ? (
        <p className="small">{t('adminCustomEngine.testCalls', { count: report.calls })}</p>
      ) : null}
      {n?.kind !== 'chat' && n?.usage && Object.keys(n.usage).length ? (
        <p className="small">
          {t('adminCustomEngine.testUsage', {
            value: Object.entries(n.usage)
              .map(([k, v]) => `${k}: ${v}`)
              .join(', '),
          })}
        </p>
      ) : null}

      <h5>{t('adminCustomEngine.testSent')}</h5>
      <p className="small">
        <code>
          {report.request.method} {report.request.path}
        </code>{' '}
        · {report.request.content_type}
      </p>
      {report.request.headers?.length ? (
        <p className="small">{t('adminCustomEngine.testHeaders', { list: report.request.headers.join(', ') })}</p>
      ) : null}
      {body ? <pre className="ce-pre">{body}</pre> : null}

      <h5>{t('adminCustomEngine.testEngineAnswer')}</h5>
      <p className="small">
        {t('adminCustomEngine.testStatus', { value: report.status, time: (report.duration_ms / 1000).toFixed(1) })}
        {report.raw_content_type ? ` · ${report.raw_content_type}` : ''}
      </p>
      {report.raw_response ? <pre className="ce-pre">{report.raw_response}</pre> : null}
      {n?.job?.last_poll_response ? (
        <>
          <h5>{t('adminCustomEngine.testLastPoll')}</h5>
          <pre className="ce-pre">{n.job.last_poll_response}</pre>
        </>
      ) : null}
    </div>
  );
}

type Normalized = NonNullable<TestReport['normalized']>;

const usageText = (usage: Record<string, number> | undefined) =>
  usage && Object.keys(usage).length
    ? t('adminCustomEngine.testChatUsage', {
        tokensIn: usage.prompt_tokens ?? '—',
        tokensOut: usage.completion_tokens ?? '—',
      })
    : t('adminCustomEngine.testChatNoUsage');

const finishText = (finish: string | undefined, raw: string | undefined) =>
  !finish ? '—' : raw && raw !== finish ? t('adminCustomEngine.testFinishRaw', { value: finish, raw }) : finish;

/** A chat test: the reply, finish and usage, then the streamed call when there was one. */
function ChatReport({ n }: { n: Normalized }): ReactNode {
  const st = n.stream;
  return (
    <div className="stack" data-testid="ce-test-chat">
      {n.text ? (
        <pre className="ce-pre" data-testid="ce-test-text">
          {n.text}
        </pre>
      ) : (
        <p className="small muted">{t('adminCustomEngine.testEmptyText')}</p>
      )}
      <dl className="ce-dl small">
        <dt>{t('adminCustomEngine.testFinish')}</dt>
        <dd>{finishText(n.finish, n.finish_raw)}</dd>
        <dt>{t('adminCustomEngine.testTokens')}</dt>
        <dd>{usageText(n.usage)}</dd>
      </dl>
      {st ? (
        <>
          <h5>{t('adminCustomEngine.testStreamed')}</h5>
          <dl className="ce-dl small" data-testid="ce-test-stream">
            <dt>{t('adminCustomEngine.testStreamStatus')}</dt>
            <dd>
              {st.status ?? '—'}
              {st.content_type ? ` · ${st.content_type}` : ''}
            </dd>
            <dt>{t('adminCustomEngine.testStreamEvents')}</dt>
            <dd>{st.events ?? 0}</dd>
            <dt>{t('adminCustomEngine.testFinish')}</dt>
            <dd>{finishText(st.finish, st.finish_raw)}</dd>
            <dt>{t('adminCustomEngine.testTokens')}</dt>
            <dd>{usageText(st.usage)}</dd>
            <dt>{t('adminCustomEngine.testStreamDone')}</dt>
            <dd>{st.done ? t('adminCustomEngine.testYes') : t('adminCustomEngine.testNo')}</dd>
          </dl>
          {st.text ? (
            <pre className="ce-pre" data-testid="ce-test-stream-text">
              {st.text}
            </pre>
          ) : (
            <p className="small muted">{t('adminCustomEngine.testEmptyText')}</p>
          )}
          {st.first_events?.length ? (
            <>
              <p className="small">{t('adminCustomEngine.testFirstEvents')}</p>
              <pre className="ce-pre ce-wrap" data-testid="ce-test-events">
                {st.first_events.join('\n')}
              </pre>
            </>
          ) : null}
        </>
      ) : null}
    </div>
  );
}
