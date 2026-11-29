import { useId, useState, type ReactNode } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { api, ApiError } from '../../lib/api';
import type { Catalog, ReportDefinition, SavedReport } from '../../lib/reports';
import {
  copyName,
  filterGallery,
  galleryCategories,
  galleryChips,
  galleryItems,
  groupGallery,
  type GalleryChip,
  type GalleryItem,
  type OrgTemplate,
} from '../../lib/reportGallery';
import { Badge, Field, Modal } from '../ui';
import { ConfirmAction } from '../ConfirmAction';
import './template-gallery.css';

const ROOT = '/api/v1/reports/org-templates';

function problem(error: unknown): string {
  if (error instanceof ApiError) return error.message;
  if (error instanceof Error) return error.message;
  return error ? 'Something went wrong. Please try again.' : '';
}

/** What a template opens in the builder with, plus notes on anything changed for the person using it. */
export interface TemplateStart {
  definition: ReportDefinition;
  notice?: string;
}

/**
 * The template gallery: built-in and organization templates grouped by
 * category, with search and category chips. Organization templates are
 * fitted to the person's access by the server before they open.
 */
export function TemplateGallery({
  catalog,
  orgTemplates,
  orgError,
  admin,
  savedReports,
  onStart,
}: {
  catalog: Catalog;
  orgTemplates: OrgTemplate[];
  orgError?: unknown;
  admin: boolean;
  savedReports: SavedReport[];
  onStart: (start: TemplateStart) => void;
}): ReactNode {
  const [query, setQuery] = useState('');
  const [chip, setChip] = useState<GalleryChip>('all');
  const [editing, setEditing] = useState<OrgTemplate>();
  const searchId = useId();
  const client = useQueryClient();
  const items = galleryItems(catalog, orgTemplates);
  const chips = galleryChips(items);
  const activeChip = chips.some((c) => c.id === chip) ? chip : 'all';
  const shown = filterGallery(items, query, activeChip);
  const groups = groupGallery(shown);
  const openOrg = useMutation({
    mutationFn: async ({ template, duplicate }: { template: OrgTemplate; duplicate: boolean }): Promise<TemplateStart> => {
      const res = await api.post<{ definition: ReportDefinition; adjustments: string[] }>(
        `${ROOT}/${encodeURIComponent(template.id)}/use`,
        {},
      );
      const definition = duplicate ? { ...res.definition, name: copyName(res.definition.name) } : res.definition;
      return { definition, notice: res.adjustments.join(' ') || undefined };
    },
    onSuccess: onStart,
  });
  // Built-in templates open at once; organization templates are fitted to
  // the person's access by the server first.
  const start = (item: GalleryItem, duplicate: boolean) => {
    if (item.builtin) onStart({ definition: duplicate ? { ...item.builtin, name: copyName(item.builtin.name) } : item.builtin });
    else if (item.org) openOrg.mutate({ template: item.org, duplicate });
  };
  const unpublish = useMutation({
    mutationFn: (t: OrgTemplate) => api.del(`${ROOT}/${encodeURIComponent(t.id)}`),
    onSuccess: () => void client.invalidateQueries({ queryKey: ['reports', 'org-templates'] }),
  });
  const clear = () => {
    setQuery('');
    setChip('all');
  };
  return (
    <section className="card stack template-gallery" aria-labelledby={`${searchId}-title`}>
      <div className="stack template-gallery-head">
        <h2 id={`${searchId}-title`}>Templates</h2>
        <p className="secondary">
          Start from a template, then adjust it. Organization templates are shared by your administrators; each one opens with
          only the data you are allowed to see.
        </p>
        <label className="template-search" htmlFor={searchId}>
          <span className="sr-only">Search templates</span>
          <input
            id={searchId}
            className="input"
            type="search"
            placeholder="Search templates"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
          />
        </label>
        <div className="template-chips" role="group" aria-label="Template categories">
          {chips.map((c) => (
            <button
              key={c.id}
              type="button"
              className={`template-chip${activeChip === c.id ? ' is-active' : ''}`}
              aria-pressed={activeChip === c.id}
              onClick={() => setChip(c.id)}
            >
              {c.label} <span className="template-chip-count">{c.count}</span>
            </button>
          ))}
        </div>
      </div>
      {orgError ? (
        <p role="alert" className="banner banner-warning">
          Organization templates could not be loaded. Built-in templates are still available.
        </p>
      ) : null}
      {openOrg.error ? (
        <p role="alert" className="banner banner-danger">
          {problem(openOrg.error)}
        </p>
      ) : null}
      {unpublish.error ? (
        <p role="alert" className="banner banner-danger">
          {problem(unpublish.error)}
        </p>
      ) : null}
      <p className="secondary small" aria-live="polite">
        {shown.length === items.length ? `${items.length} templates` : `${shown.length} of ${items.length} templates`}
      </p>
      {!groups.length && (
        <div className="stack">
          <p>{items.length ? 'No templates match your search.' : 'No templates are available.'}</p>
          {items.length > 0 && (
            <button type="button" className="btn template-tap" onClick={clear}>
              Clear search
            </button>
          )}
        </div>
      )}
      {groups.map((g) => (
        <section key={g.id} className="stack template-group" aria-labelledby={`${searchId}-${g.id}`}>
          <h3 id={`${searchId}-${g.id}`} className="template-group-title">
            {g.label} <span className="secondary small">{g.items.length}</span>
          </h3>
          <div className="template-grid">
            {g.items.map((item) => (
              <article className="template-card" key={item.key} aria-label={item.name}>
                <div className="template-card-top">
                  <h4>{item.name}</h4>
                  {item.kind === 'organization' ? (
                    <Badge tone="primary">Organization</Badge>
                  ) : (
                    <Badge tone="neutral">Built-in</Badge>
                  )}
                </div>
                <p className="template-question">{item.question || 'No question added yet.'}</p>
                <p className="secondary small template-what">
                  <span className="sr-only">What you get: </span>
                  {item.whatYouGet}
                </p>
                {item.org && admin && (
                  <p className="secondary small">
                    Version {item.org.version}
                    {item.org.updated_by_name ? ` · updated by ${item.org.updated_by_name}` : ''}
                  </p>
                )}
                <div className="template-actions">
                  <button
                    type="button"
                    className="btn btn-primary template-tap"
                    aria-label={`Use ${item.name}`}
                    disabled={openOrg.isPending}
                    onClick={() => start(item, false)}
                  >
                    Use template
                  </button>
                  <button
                    type="button"
                    className="btn btn-ghost template-tap"
                    aria-label={`Duplicate ${item.name}`}
                    disabled={openOrg.isPending}
                    onClick={() => start(item, true)}
                  >
                    Duplicate
                  </button>
                  {item.org && admin && (
                    <>
                      <button
                        type="button"
                        className="btn btn-ghost template-tap"
                        aria-label={`Edit ${item.name}`}
                        onClick={() => setEditing(item.org)}
                      >
                        Edit
                      </button>
                      <ConfirmAction
                        label={`Unpublish ${item.name}`}
                        consequence={`Unpublish ${item.name}? People will no longer see it in the gallery. Reports they already saved from it are not affected.`}
                        busy={unpublish.isPending}
                        onConfirm={() => unpublish.mutate(item.org!)}
                      >
                        Unpublish
                      </ConfirmAction>
                    </>
                  )}
                </div>
              </article>
            ))}
          </div>
        </section>
      ))}
      {editing && (
        <PublishTemplateDialog
          mode={{ kind: 'update', template: editing }}
          savedReports={savedReports}
          onClose={() => setEditing(undefined)}
        />
      )}
    </section>
  );
}

/**
 * Publish a saved report as an organization template, or update one (a new
 * version). Administrators only; the server refuses everyone else.
 */
export function PublishTemplateDialog({
  mode,
  savedReports,
  onClose,
}: {
  mode: { kind: 'publish'; report: SavedReport } | { kind: 'update'; template: OrgTemplate };
  savedReports: SavedReport[];
  onClose: () => void;
}): ReactNode {
  const client = useQueryClient();
  const start =
    mode.kind === 'publish'
      ? { name: mode.report.definition.name, question: '', category: 'organization' }
      : { name: mode.template.name, question: mode.template.question, category: mode.template.category };
  const [name, setName] = useState(start.name);
  const [question, setQuestion] = useState(start.question);
  const [category, setCategory] = useState(start.category);
  const [source, setSource] = useState('');
  const [done, setDone] = useState('');
  const save = useMutation({
    mutationFn: () => {
      const body = { name: name.trim(), question: question.trim(), category };
      return mode.kind === 'publish'
        ? api.post<{ template: OrgTemplate }>(ROOT, { ...body, report_id: mode.report.id })
        : api.put<{ template: OrgTemplate }>(`${ROOT}/${encodeURIComponent(mode.template.id)}`, {
            ...body,
            version: mode.template.version,
            ...(source ? { report_id: source } : {}),
          });
    },
    onSuccess: ({ template }) => {
      void client.invalidateQueries({ queryKey: ['reports', 'org-templates'] });
      setDone(
        mode.kind === 'publish'
          ? `${template.name} is now in everyone's template gallery.`
          : `${template.name} is updated (version ${template.version}).`,
      );
    },
  });
  const nameProblem = !name.trim() ? 'Enter a name.' : name.trim().length > 120 ? 'Use 120 characters or fewer.' : '';
  const questionProblem = question.trim().length > 300 ? 'Use 300 characters or fewer.' : '';
  const title = mode.kind === 'publish' ? 'Publish as organization template' : `Edit ${mode.template.name}`;
  return (
    <Modal
      open
      onClose={onClose}
      title={title}
      description={
        mode.kind === 'publish'
          ? 'Everyone in your organization will see this template. When someone uses it, it opens with only the data they are allowed to see.'
          : 'Saving creates a new version. People who already saved a report from this template keep their copy.'
      }
      footer={
        done ? (
          <button type="button" className="btn btn-primary template-tap" onClick={onClose}>
            Done
          </button>
        ) : (
          <>
            <button type="button" className="btn template-tap" onClick={onClose}>
              Cancel
            </button>
            <button
              type="button"
              className="btn btn-primary template-tap"
              disabled={!!nameProblem || !!questionProblem || save.isPending}
              onClick={() => save.mutate()}
            >
              {save.isPending ? 'Saving…' : mode.kind === 'publish' ? 'Publish' : 'Save new version'}
            </button>
          </>
        )
      }
    >
      {done ? (
        <p role="status">{done}</p>
      ) : (
        <>
          <Field label="Template name" error={nameProblem && name ? nameProblem : undefined} required>
            <input className="input" value={name} maxLength={120} onChange={(e) => setName(e.target.value)} />
          </Field>
          <Field label="Question it answers" hint="One short sentence shown on the card." error={questionProblem || undefined}>
            <textarea
              className="textarea"
              rows={2}
              value={question}
              maxLength={300}
              placeholder="For example: Which teams spent the most this month?"
              onChange={(e) => setQuestion(e.target.value)}
            />
          </Field>
          <Field label="Category">
            <select className="input" value={category} onChange={(e) => setCategory(e.target.value)}>
              {galleryCategories.map((c) => (
                <option key={c.id} value={c.id}>
                  {c.label}
                </option>
              ))}
            </select>
          </Field>
          {mode.kind === 'update' && (
            <Field label="Report settings" hint="Replacing copies the saved report's current settings into the new version.">
              <select className="input" value={source} onChange={(e) => setSource(e.target.value)}>
                <option value="">Keep the published settings</option>
                {savedReports.map((r) => (
                  <option key={r.id} value={r.id}>
                    Replace with {r.definition.name}
                  </option>
                ))}
              </select>
            </Field>
          )}
          {mode.kind === 'publish' && (
            <p className="secondary small">
              Publishes a copy of {mode.report.definition.name}. Later changes to your saved report do not change the template
              until you update it.
            </p>
          )}
          {save.error ? (
            <p role="alert" className="banner banner-danger">
              {problem(save.error)}
            </p>
          ) : null}
        </>
      )}
    </Modal>
  );
}
