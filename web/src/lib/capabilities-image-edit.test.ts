import { describe, expect, it } from 'vitest';
import { CAPABILITY_GROUPS, capabilityLabel, capabilityValueText } from './capabilities';

describe('image editing capabilities', () => {
  it('lists editing and its picture limit in the capability editor', () => {
    const group = CAPABILITY_GROUPS.find((g) => g.id === 'image');
    expect(group?.label).toBe('Image editing');
    expect(group?.keys).toEqual(['image.edit', 'image.edit_max_images']);
    expect(capabilityLabel('image.edit')).toBe('Edits and combines pictures');
    expect(capabilityLabel('image.edit_max_images')).toBe('Most pictures per edit');
    expect(capabilityValueText(4)).toBe('4');
  });
});
