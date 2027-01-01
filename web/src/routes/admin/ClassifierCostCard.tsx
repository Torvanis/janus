import { useState, type ReactNode } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { api } from '../../lib/api';
import { AsyncSection, useToast } from '../../components/ui';
import type { ClassifierCostMode, ClassifierCostSetting } from '../../lib/types';

const PATH = '/api/v1/admin/system/classifier-cost';

const CHOICES: Array<{ mode: ClassifierCostMode; label: string; hint: string }> = [
  {
    mode: 'separate',
    label: 'Separate pool',
    hint: 'Runs have a line of their own with their count and cost, and use nobody’s budget.',
  },
  {
    mode: 'request',
    label: 'Add to the request',
    hint: 'The cost goes to the person, team, token and model of the request that caused the run, and counts toward their budgets.',
  },
];

/** Settings → General: who the cost of Janus's own classifier calls belongs to. */
export function ClassifierCostCard(): ReactNode {
  const queryClient = useQueryClient();
  const toast = useToast();
  const [picked, setPicked] = useState<ClassifierCostMode | null>(null);
  const setting = useQuery({
    queryKey: ['admin', 'classifier-cost'],
    queryFn: () => api.get<ClassifierCostSetting>(PATH),
  });
  const save = useMutation({
    mutationFn: (mode: ClassifierCostMode) => api.put<ClassifierCostSetting>(PATH, { mode }),
    onSuccess: (saved) => {
      queryClient.setQueryData(['admin', 'classifier-cost'], saved);
      setPicked(null);
      toast('Saved. New requests use this setting.');
    },
    onError: (error: Error) => toast(error.message, 'danger'),
  });

  return (
    <section className="card" id="classifier-cost" aria-labelledby="classifier-cost-heading">
      <AsyncSection query={setting}>
        {(data) => {
          const mode = picked ?? data.mode;
          return (
            <form
              className="stack"
              onSubmit={(e) => {
                e.preventDefault();
                save.mutate(mode);
              }}
            >
              <div>
                <h2 id="classifier-cost-heading" className="card-title" style={{ margin: 0 }}>
                  Cost of classifier runs
                </h2>
                <p className="small secondary" style={{ margin: 'var(--janus-space-1) 0 0' }}>
                  Janus calls models for security checks, Auto-routing and Usage insights. These runs never count as requests. A
                  change applies to new requests.
                </p>
              </div>
              <fieldset className="stack" disabled={save.isPending} style={{ border: 0, padding: 0, margin: 0 }}>
                <legend className="field-label">Count the cost</legend>
                {CHOICES.map((c) => (
                  <label key={c.mode} className="row" style={{ gap: 'var(--janus-space-2)', alignItems: 'flex-start' }}>
                    <input
                      type="radio"
                      name="classifier-cost"
                      value={c.mode}
                      checked={mode === c.mode}
                      onChange={() => setPicked(c.mode)}
                      aria-label={c.label}
                      aria-describedby={`classifier-cost-${c.mode}`}
                    />
                    <span>
                      <strong>{c.label}</strong>
                      <span id={`classifier-cost-${c.mode}`} className="small secondary" style={{ display: 'block' }}>
                        {c.hint}
                      </span>
                    </span>
                  </label>
                ))}
              </fieldset>
              <div>
                <button type="submit" className="btn btn-primary" disabled={mode === data.mode || save.isPending}>
                  Save
                </button>
              </div>
            </form>
          );
        }}
      </AsyncSection>
    </section>
  );
}
