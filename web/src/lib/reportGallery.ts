import type { Catalog, ReportDefinition } from './reports';

/** Gallery categories, in display order. Ids match the server's org template categories. */
export const galleryCategories = [
  { id: 'spending', label: 'Spending and budgets' },
  { id: 'usage', label: 'Usage and adoption' },
  { id: 'reliability', label: 'Reliability and performance' },
  { id: 'security', label: 'Security and governance' },
  { id: 'data_quality', label: 'Data quality' },
  { id: 'organization', label: 'Organization templates' },
] as const;
export type GalleryCategory = (typeof galleryCategories)[number]['id'];

export function categoryLabel(id: string): string {
  return galleryCategories.find((c) => c.id === id)?.label ?? 'Organization templates';
}

/** Where each built-in template sits in the gallery. Unknown ids go to Usage and adoption. */
const builtinCategory: Record<string, GalleryCategory> = {
  forecast: 'spending',
  chargeback: 'spending',
  quotas: 'spending',
  efficiency: 'spending',
  executive: 'usage',
  usage: 'usage',
  team_usage: 'usage',
  adoption: 'usage',
  portfolio: 'usage',
  integrations: 'usage',
  reliability: 'reliability',
  provider_sla: 'reliability',
  migration: 'reliability',
  security: 'security',
  credentials: 'security',
  governance: 'security',
  data_quality: 'data_quality',
};

// Template guidance is copy, not report data; definitions still come from the catalog.
export const templateQuestions: Record<string, string> = {
  executive: 'What changed in activity, adoption, and service health?',
  usage: 'How is usage changing, and which models are driving it?',
  team_usage: 'How much does each team use, and with which models?',
  adoption: 'Who is using the service, and where is engagement growing?',
  portfolio: 'Which models are being used, and how does their performance compare?',
  quotas: 'Where is usage approaching the limits you have set?',
  reliability: 'Where are errors and slow responses affecting the experience?',
  efficiency: 'Where could token usage and caching be more efficient?',
  integrations: 'Which applications and integrations are driving activity?',
  governance: 'Where do access and policy signals need attention?',
  data_quality: 'Which records have gaps that could affect your conclusions?',
  forecast: 'Will spending stay within budget by the end of the month?',
  chargeback: 'How much should each cost center, project or team be charged?',
  security: 'What did safety checks find and stop, for whom, and with which models?',
  provider_sla: 'Which providers missed their availability or speed targets?',
  migration: 'Did moving to a new model change cost, speed or errors?',
  credentials: 'Which keys and credentials have gone unused and could be revoked?',
};

/** An organization template as GET /reports/org-templates lists it. */
export interface OrgTemplate {
  id: string;
  name: string;
  question: string;
  category: string;
  version: number;
  template: string;
  sections: string[];
  dimensions: string[];
  metrics: string[];
  scope: string;
  updated_at: string;
  updated_by_name?: string;
  /** Administrators only. */
  definition?: ReportDefinition;
  source_report_id?: string;
}

export interface GalleryItem {
  key: string;
  kind: 'builtin' | 'organization';
  name: string;
  question: string;
  category: GalleryCategory;
  whatYouGet: string;
  builtin?: ReportDefinition;
  org?: OrgTemplate;
}

/** Lower-case the first letter for use mid-sentence, keeping acronyms ("USD", "SLA"). */
function midSentence(text: string): string {
  return /^[A-Z]{2}/.test(text) ? text : text.charAt(0).toLowerCase() + text.slice(1);
}

function list(items: string[], max = 3): string {
  const shown = items.slice(0, max);
  const rest = items.length - shown.length;
  return rest > 0 ? `${shown.join(', ')} and ${rest} more` : shown.join(', ');
}

/** One line: the sections a report adds, its grouping and its main numbers. */
export function whatYouGet(
  d: Pick<ReportDefinition, 'template' | 'sections' | 'dimensions' | 'metrics'>,
  catalog?: Pick<Catalog, 'templates' | 'dimensions' | 'metrics'>,
): string {
  const sectionName = (id: string) => catalog?.templates.find((t) => t.template === id)?.name ?? id.replaceAll('_', ' ');
  const dimName = (id: string) => midSentence(catalog?.dimensions.find((x) => x.id === id)?.label ?? id.replaceAll('_', ' '));
  const metricName = (id: string) => midSentence(catalog?.metrics.find((x) => x.id === id)?.label ?? id.replaceAll('_', ' '));
  const sections = (d.sections ?? []).length ? (d.sections ?? []) : d.template ? [d.template] : [];
  const parts: string[] = [];
  if (sections.length) parts.push(`${list(sections.map(sectionName), 2)} ${sections.length === 1 ? 'section' : 'sections'}`);
  if (d.dimensions.length) parts.push(`by ${list(d.dimensions.map(dimName))}`);
  if (d.metrics.length) parts.push(list(d.metrics.map(metricName)));
  return parts.join(' · ');
}

/** Built-in and organization templates as gallery cards. */
export function galleryItems(catalog: Catalog | undefined, org: OrgTemplate[] | undefined): GalleryItem[] {
  const builtins: GalleryItem[] = (catalog?.templates ?? []).map((t) => ({
    key: `builtin:${t.template}`,
    kind: 'builtin',
    name: t.name,
    question: templateQuestions[t.template] ?? `What does ${t.name.toLowerCase()} show for this audience and period?`,
    category: builtinCategory[t.template] ?? 'usage',
    whatYouGet: whatYouGet(t, catalog),
    builtin: t,
  }));
  const orgs: GalleryItem[] = (org ?? []).map((t) => ({
    key: `org:${t.id}`,
    kind: 'organization',
    name: t.name,
    question: t.question,
    category: galleryCategories.some((c) => c.id === t.category) ? (t.category as GalleryCategory) : 'organization',
    whatYouGet: whatYouGet(t, catalog),
    org: t,
  }));
  return [...orgs, ...builtins];
}

/** All, or one category id. */
export type GalleryChip = 'all' | GalleryCategory;

/** Cards matching the search text (name, question, what you get) and chip. */
export function filterGallery(items: GalleryItem[], query: string, chip: GalleryChip): GalleryItem[] {
  const words = query.toLowerCase().split(/\s+/).filter(Boolean);
  return items.filter((item) => {
    if (chip !== 'all' && item.category !== chip) return false;
    const text = `${item.name} ${item.question} ${item.whatYouGet} ${categoryLabel(item.category)}`.toLowerCase();
    return words.every((w) => text.includes(w));
  });
}

/** Cards grouped by category in display order; empty groups are left out. Organization templates lead each group. */
export function groupGallery(items: GalleryItem[]): { id: GalleryCategory; label: string; items: GalleryItem[] }[] {
  return galleryCategories
    .map((c) => ({ id: c.id, label: c.label, items: items.filter((i) => i.category === c.id) }))
    .filter((g) => g.items.length > 0);
}

/** Chips worth showing: All plus each category that has at least one card. */
export function galleryChips(items: GalleryItem[]): { id: GalleryChip; label: string; count: number }[] {
  return [
    { id: 'all' as GalleryChip, label: 'All', count: items.length },
    ...galleryCategories
      .map((c) => ({ id: c.id as GalleryChip, label: c.label, count: items.filter((i) => i.category === c.id).length }))
      .filter((c) => c.count > 0),
  ];
}

/** "Copy of …", never "Copy of Copy of …" twice over: repeated copies are numbered. */
export function copyName(name: string, taken: string[] = []): string {
  const base = `Copy of ${name.replace(/^Copy of /, '').replace(/ \(\d+\)$/, '')}`.trim();
  const used = new Set(taken.map((n) => n.trim().toLowerCase()));
  if (!used.has(base.toLowerCase())) return base;
  for (let i = 2; ; i++) if (!used.has(`${base} (${i})`.toLowerCase())) return `${base} (${i})`;
}

/**
 * The definition a duplicate starts from: a new name, and a scope the person
 * may use (organization only for administrators, a team only if they lead
 * it). The server checks again on save and run.
 */
export function duplicateDefinition(
  d: ReportDefinition,
  opts: { admin: boolean; ledTeams: string[]; taken?: string[] },
): { definition: ReportDefinition; narrowed: boolean } {
  let scope = d.scope;
  let teamID = d.team_id ?? '';
  if (scope === 'organization' && !opts.admin) {
    scope = 'self';
    teamID = '';
  }
  if (scope === 'team' && !opts.admin && !opts.ledTeams.includes(teamID)) {
    scope = 'self';
    teamID = '';
  }
  const narrowed = scope !== d.scope;
  return {
    definition: {
      ...d,
      name: copyName(d.name, opts.taken),
      scope,
      team_id: teamID,
      ...(narrowed && d.parameters ? { parameters: d.parameters.filter((p) => scope === 'team' || p !== 'team') } : {}),
    },
    narrowed,
  };
}
