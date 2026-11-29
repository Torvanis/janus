/**
 * Saved views of a saved report's results: per table, hidden columns, sort
 * and search, kept on the server per person. The reader keeps the same
 * state in the address (so a link shows what you see); a saved view fills
 * the address when the result opens, and saving reads it back.
 */
export interface ReportTableView {
  hidden?: string[];
  sort?: string;
  dir?: 'asc' | 'desc' | '';
  q?: string;
}
export interface ReportView {
  tables: Record<string, ReportTableView>;
  updated_at?: string;
}
/** One result table: its server key (main, section id) and its address prefix. */
export interface ViewPanel {
  tableKey: string;
  name: string;
}

const SORT = /^(.*):(asc|desc)$/;

/** The view the address currently describes. Tables with nothing set are left out. */
export function viewFromParams(params: URLSearchParams, panels: ViewPanel[]): ReportView {
  const tables: Record<string, ReportTableView> = {};
  for (const { tableKey, name } of panels) {
    const t: ReportTableView = {};
    const hidden = (params.get(`${name}.hide`) ?? '').split(',').filter(Boolean);
    if (hidden.length) t.hidden = hidden;
    const sort = SORT.exec(params.get(`${name}.sort`) ?? '');
    if (sort?.[1]) {
      t.sort = sort[1];
      t.dir = sort[2] as 'asc' | 'desc';
    }
    const q = (params.get(`${name}.q`) ?? '').trim();
    if (q) t.q = q;
    if (t.hidden || t.sort || t.q) tables[tableKey] = t;
  }
  return { tables };
}

/** Address updates that show a view (and clear what it does not set). */
export function viewParams(view: ReportView | null | undefined, panels: ViewPanel[]): Record<string, string | null> {
  const out: Record<string, string | null> = {};
  for (const { tableKey, name } of panels) {
    const t = view?.tables?.[tableKey];
    out[`${name}.hide`] = t?.hidden?.length ? t.hidden.join(',') : null;
    out[`${name}.sort`] = t?.sort ? `${t.sort}:${t.dir === 'desc' ? 'desc' : 'asc'}` : null;
    out[`${name}.q`] = t?.q || null;
    out[`${name}.page`] = null;
  }
  return out;
}

/** True when the address already sets any table state of these panels. */
export function hasViewParams(params: URLSearchParams, panels: ViewPanel[]): boolean {
  return panels.some(({ name }) => ['hide', 'sort', 'q'].some((k) => params.has(`${name}.${k}`)));
}
