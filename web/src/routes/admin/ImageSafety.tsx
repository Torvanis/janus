/**
 * Image and video safety: the vision classifier that checks every picture
 * a model sends back, and the video-capable model that checks every video.
 *
 * - ImageSafetyCard (Child Safety page): always on for children; choose
 *   the classifiers here. With none chosen, children cannot make pictures
 *   (or videos).
 * - ImageSafetyCheckOptions / VideoSafetyCheckOptions (Security → policy
 *   editor): the adult checks' categories and classifier.
 */
import { useEffect, useState, type ReactNode } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { api } from '../../lib/api';
import type { ImageSafetyDoc, Model, SecgwCheck } from '../../lib/types';
import { Badge, Field, useToast } from '../../components/ui';
import { t } from '../../lib/i18n';

export const IMAGE_SAFETY_KEY = ['admin', 'image-safety'] as const;
const URL = '/api/v1/admin/image-safety';

export function useImageSafety() {
  return useQuery({ queryKey: IMAGE_SAFETY_KEY, queryFn: () => api.get<ImageSafetyDoc>(URL) });
}

/** The categories a new adult check enforces (mirrors the server default). */
export const IMAGE_ADULT_DEFAULTS = ['sexual', 'sexual_minors', 'violence', 'self_harm', 'hate'];

function stateBadge(state: ImageSafetyDoc['state'] | undefined): ReactNode {
  if (state === 'ready') return <Badge tone="success">{t('imageSafety.stateReady')}</Badge>;
  if (state === 'unavailable') return <Badge tone="danger">{t('imageSafety.stateUnavailable')}</Badge>;
  return <Badge tone="warning">{t('imageSafety.stateNotConfigured')}</Badge>;
}

/** Child Safety → Image safety. */
export function ImageSafetyCard(): ReactNode {
  const q = useImageSafety();
  const qc = useQueryClient();
  const toast = useToast();
  const [picked, setPicked] = useState('');
  useEffect(() => setPicked(q.data?.settings.classifier_model_id ?? ''), [q.data]);
  const save = useMutation({
    mutationFn: () => api.put<ImageSafetyDoc>(URL, { ...(q.data?.settings ?? {}), classifier_model_id: picked }),
    onSuccess: (d) => {
      qc.setQueryData(IMAGE_SAFETY_KEY, d);
      void qc.invalidateQueries({ queryKey: ['admin', 'child-safety'] });
      toast(t('imageSafety.saved'), 'success');
    },
    onError: (e: Error) => toast(e.message, 'danger'),
  });
  const d = q.data;
  return (
    <section className="card" aria-labelledby="cs-images">
      <div className="card-header">
        <h2 id="cs-images" style={{ margin: 0 }}>
          {t('imageSafety.cardTitle')}
        </h2>
        {d ? stateBadge(d.state) : null}
      </div>
      <p className="small" style={{ margin: '0 0 8px' }}>
        {d && d.classifier ? t('imageSafety.alwaysOn', { name: d.classifier }) : t('imageSafety.alwaysOnNone')}
      </p>
      <p className="small muted" style={{ margin: '0 0 8px' }}>
        {t('imageSafety.childRule')}
      </p>
      {d ? (
        <>
          <Field label={t('imageSafety.classifierLabel')} hint={t('imageSafety.classifierHint')}>
            <select
              className="select"
              aria-label={t('imageSafety.classifierLabel')}
              value={picked}
              onChange={(e) => setPicked(e.target.value)}
            >
              <option value="">{t('imageSafety.classifierNone')}</option>
              {d.classifiers.map((c) => (
                <option key={c.id} value={c.id}>
                  {c.name} · {c.upstream_name}
                </option>
              ))}
            </select>
          </Field>
          <div style={{ display: 'flex', gap: 8, marginTop: 8 }}>
            <button
              type="button"
              className="btn btn-primary"
              disabled={save.isPending || picked === d.settings.classifier_model_id}
              onClick={() => save.mutate()}
            >
              {t('imageSafety.save')}
            </button>
          </div>
          <VideoSafetySection doc={d} />
        </>
      ) : null}
    </section>
  );
}

/** The video part of the card: the video classifier and the child rule. */
function VideoSafetySection({ doc }: { doc: ImageSafetyDoc }): ReactNode {
  const qc = useQueryClient();
  const toast = useToast();
  const savedID = doc.settings.video_classifier_model_id ?? '';
  const savedRequire = doc.child_video_require_check ?? true;
  const [picked, setPicked] = useState(savedID);
  const [require, setRequire] = useState(savedRequire);
  useEffect(() => {
    setPicked(savedID);
    setRequire(savedRequire);
  }, [savedID, savedRequire]);
  const save = useMutation({
    mutationFn: () =>
      api.put<ImageSafetyDoc>(URL, {
        ...doc.settings,
        video_classifier_model_id: picked,
        child_video_require_check: require,
      }),
    onSuccess: (d) => {
      qc.setQueryData(IMAGE_SAFETY_KEY, d);
      void qc.invalidateQueries({ queryKey: ['admin', 'child-safety'] });
      toast(t('imageSafety.videoSaved'), 'success');
    },
    onError: (e: Error) => toast(e.message, 'danger'),
  });
  const models = doc.video_classifiers ?? [];
  const limits = doc.video_limits;
  return (
    <div className="stack" style={{ gap: 8, marginTop: 16 }}>
      <div className="card-header" style={{ padding: 0 }}>
        <h3 style={{ margin: 0 }}>{t('imageSafety.videoTitle')}</h3>
        {stateBadge(doc.video_state)}
      </div>
      <p className="small" style={{ margin: 0 }}>
        {doc.video_classifier ? t('imageSafety.videoOn', { name: doc.video_classifier }) : t('imageSafety.videoOffNone')}
      </p>
      <Field label={t('imageSafety.videoClassifierLabel')} hint={t('imageSafety.videoClassifierHint')}>
        <select
          className="select"
          aria-label={t('imageSafety.videoClassifierLabel')}
          value={picked}
          onChange={(e) => setPicked(e.target.value)}
        >
          <option value="">{t('imageSafety.videoClassifierNone')}</option>
          {models.map((c) => (
            <option key={c.id} value={c.id}>
              {c.name} · {c.upstream_name}
            </option>
          ))}
        </select>
      </Field>
      {models.length === 0 ? (
        <p className="small muted" style={{ margin: 0 }}>
          {t('imageSafety.videoNoModels')}
        </p>
      ) : null}
      <label className="switch" style={{ alignItems: 'flex-start' }}>
        <input
          type="checkbox"
          aria-label={t('imageSafety.videoRequireLabel')}
          checked={require}
          disabled={!picked}
          onChange={(e) => setRequire(e.target.checked)}
        />
        <span>
          {t('imageSafety.videoRequireLabel')}
          <span className="small muted" style={{ display: 'block' }}>
            {t('imageSafety.videoRequireHint')}
          </span>
        </span>
      </label>
      {limits ? (
        <p className="small muted" style={{ margin: 0 }}>
          {t('imageSafety.videoLimits', {
            size: Math.round(limits.max_bytes / (1 << 20)),
            max: limits.max_seconds,
            time: Math.round(limits.timeout_ms / 1000),
          })}
        </p>
      ) : null}
      <div style={{ display: 'flex', gap: 8 }}>
        <button
          type="button"
          className="btn btn-primary"
          disabled={save.isPending || (picked === savedID && require === savedRequire)}
          onClick={() => save.mutate()}
        >
          {t('imageSafety.videoSave')}
        </button>
      </div>
    </div>
  );
}

/** Security → policy editor → Image safety check options. */
export function ImageSafetyCheckOptions({
  check,
  classifiers,
  onOption,
  onChange,
}: {
  check: SecgwCheck;
  classifiers: Model[];
  onOption: (key: string, value: unknown) => void;
  onChange: (patch: Partial<SecgwCheck>) => void;
}): ReactNode {
  const q = useImageSafety();
  const decision = classifiers.filter((m) => m.classifier_role === 'decision');
  return (
    <div className="stack" style={{ gap: 8 }}>
      <p className="small muted" style={{ margin: 0 }}>
        {t('imageSafety.checkIntro')}
      </p>
      <Field label={t('imageSafety.checkClassifierLabel')} hint={t('imageSafety.checkClassifierHint')}>
        <select
          className="select"
          aria-label={t('imageSafety.checkClassifierLabel')}
          value={check.classifier_model_id ?? ''}
          onChange={(e) => onChange({ classifier_model_id: e.target.value || undefined })}
        >
          <option value="">
            {q.data?.classifier
              ? t('imageSafety.checkUseSetting', { name: q.data.classifier })
              : t('imageSafety.checkUseSettingNone')}
          </option>
          {decision.map((m) => (
            <option key={m.id} value={m.id}>
              {m.display_name || m.name}
            </option>
          ))}
        </select>
      </Field>
      <CategoryToggles check={check} onOption={onOption} />
    </div>
  );
}

/** The category switches an image or video check acts on. */
function CategoryToggles({ check, onOption }: { check: SecgwCheck; onOption: (key: string, value: unknown) => void }): ReactNode {
  const q = useImageSafety();
  const cats = (q.data?.categories ?? []).filter((c) => c.slug !== 'safe');
  const raw = check.options?.categories;
  const enforced = Array.isArray(raw) && raw.length > 0 ? raw.map(String) : IMAGE_ADULT_DEFAULTS;
  const toggle = (slug: string, on: boolean) => {
    const next = on ? Array.from(new Set([...enforced, slug])) : enforced.filter((s) => s !== slug);
    onOption('categories', next);
  };
  return (
    <fieldset className="stack" style={{ gap: 4, border: 0, padding: 0, margin: 0 }}>
      <legend style={{ fontWeight: 500 }}>{t('imageSafety.categoriesLegend')}</legend>
      {cats.map((c) => {
        const always = !!c.always_blocks;
        return (
          <label className="switch" key={c.slug} style={{ alignItems: 'flex-start' }}>
            <input
              type="checkbox"
              aria-label={c.name}
              checked={always || enforced.includes(c.slug)}
              disabled={always}
              onChange={(e) => toggle(c.slug, e.target.checked)}
            />
            <span>
              {c.name}
              <span className="small muted" style={{ display: 'block' }}>
                {always ? t('imageSafety.alwaysBlocks') : c.description}
              </span>
            </span>
          </label>
        );
      })}
    </fieldset>
  );
}

/** Security → policy editor → Video safety check options. */
export function VideoSafetyCheckOptions({
  check,
  onOption,
  onChange,
}: {
  check: SecgwCheck;
  onOption: (key: string, value: unknown) => void;
  onChange: (patch: Partial<SecgwCheck>) => void;
}): ReactNode {
  const q = useImageSafety();
  const models = q.data?.video_classifiers ?? [];
  return (
    <div className="stack" style={{ gap: 8 }}>
      <p className="small muted" style={{ margin: 0 }}>
        {t('imageSafety.videoCheckIntro')}
      </p>
      <Field label={t('imageSafety.checkClassifierLabel')} hint={t('imageSafety.videoCheckClassifierHint')}>
        <select
          className="select"
          aria-label={t('imageSafety.videoCheckClassifierLabel')}
          value={check.classifier_model_id ?? ''}
          onChange={(e) => onChange({ classifier_model_id: e.target.value || undefined })}
        >
          <option value="">
            {q.data?.video_classifier
              ? t('imageSafety.videoCheckUseSetting', { name: q.data.video_classifier })
              : t('imageSafety.videoCheckUseSettingNone')}
          </option>
          {models.map((m) => (
            <option key={m.id} value={m.id}>
              {m.name} · {m.upstream_name}
            </option>
          ))}
        </select>
      </Field>
      <CategoryToggles check={check} onOption={onOption} />
    </div>
  );
}
