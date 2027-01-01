package store

import "context"

// reportModelNames is how reports name models: the name administrators gave
// the model, as on every other page. Models that would share a name also say
// which provider they are from.
func (s *Store) reportModelNames(ctx context.Context, ids []string) (map[string]string, error) {
	names, providers := map[string]string{}, map[string]string{}
	same := map[string]int{}
	err := s.scanIn(ctx, reportUnique(ids), func(scan func(...any) error) error {
		var id, provider string
		var m Model
		if err := scan(&id, &m.Name, &m.DisplayName, &provider); err != nil {
			return err
		}
		names[id], providers[id] = m.PublicName(), provider
		same[m.PublicName()]++
		return nil
	}, `SELECT m.id, m.name, m.display_name, COALESCE(u.name, '') FROM model m LEFT JOIN upstream u ON u.id = m.upstream_id WHERE m.id IN (`, ``)
	for id, name := range names {
		if same[name] > 1 && providers[id] != "" {
			names[id] = name + " (" + providers[id] + ")"
		}
	}
	return names, err
}
