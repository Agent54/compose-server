import { strict as assert } from 'node:assert';
import { test } from 'node:test';

import { refreshProjectsFromServer } from '../src/lib/central/api.ts';
import { projectSections } from '../src/lib/central/project-groups.ts';
import { initialUiState } from '../src/lib/central/sample-data.ts';

test('sidebar grouping keeps independent projects, sort order and distinct path components', async () => {
	const originalFetch = globalThis.fetch;
	globalThis.fetch = async () => Response.json([
		{ Name: 'shop-b', group: 'shop', checkoutKind: 'workspace', ConfigFiles: '/stacks/team/shop-b/compose.yaml' },
		{ Name: 'shop', ConfigFiles: '/stacks/other/compose.yaml' },
		{ Name: 'shop-a', group: 'shop', ConfigFiles: '/stacks/team/shop-a/compose.yaml,/stacks/team/shop-a/compose.override.yaml' },
		{ Name: 'single-a', group: 'single', checkoutKind: 'fork', ConfigFiles: '/stacks/single/compose.yaml' }
	]);
	try {
		const { projects } = await refreshProjectsFromServer(initialUiState[0]);
		const sections = projectSections(projects);
		assert.deepEqual(sections.map((section) => section.name), ['shop', undefined, undefined]);
		assert.deepEqual(sections[0].rows.map(({ project, path }) => [project.id, path]), [
			['shop-b', 'shop-b/compose.yaml'],
			['shop-a', 'shop-a/compose.yaml']
		]);
		assert.equal(sections[0].rows[1].project.path, '/stacks/team/shop-a/compose.yaml,/stacks/team/shop-a/compose.override.yaml');
		assert.equal(sections[1].rows[0].project.id, 'shop');
		assert.equal(sections[2].rows[0].path, '');
		assert.equal(sections[0].rows[0].project.checkoutKind, 'workspace');
		assert.equal(sections[1].rows[0].project.checkoutKind, undefined);
		assert.equal(sections[2].rows[0].project.checkoutKind, 'fork');

		const collapsed = new Set(['shop']);
		assert.equal(projectSections(projects, '', collapsed)[0].expanded, false);
		const filtered = projectSections(projects, 'SHOP-A/', collapsed);
		assert.equal(filtered.length, 1);
		assert.equal(filtered[0].expanded, true);
		assert.deepEqual(filtered[0].rows.map((row) => row.path), ['shop-a/compose.yaml']);
		assert.equal(projectSections(projects, '', collapsed)[0].expanded, false);

		const custom = projects.slice(0, 2).map((project) => ({ ...project, group: 'MixedCase', path: '' }));
		assert.equal(projectSections(custom, 'mixedcase')[0].rows.length, 2);
	} finally {
		globalThis.fetch = originalFetch;
	}
});
