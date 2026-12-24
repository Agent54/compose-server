import { strict as assert } from 'node:assert';
import { test } from 'node:test';

import { refreshProjectsFromServer } from '../src/lib/central/api.ts';
import type { UiState } from '../src/lib/central/types.ts';

const ui: UiState = {
	id: 'app',
	serverUrl: 'http://127.0.0.1:8094',
	apiVersion: '1.24',
	filter: '',
	sortBy: 'status',
	autoRefreshPaused: false,
	selectedProjectId: '',
	selectedContainerId: '',
	status: 'connected',
	statusDetail: ''
};

test('projects carry the Compose load error from the listing', async () => {
	const originalFetch = globalThis.fetch;
	globalThis.fetch = () =>
		Promise.resolve(
			Response.json([
				{
					ID: 'broken',
					Name: 'broken',
					Status: 'error',
					ConfigFiles: '/stacks/broken/compose.yaml',
					Reason: 'service "web" depends on undefined service "db"'
				},
				{
					ID: 'demo',
					Name: 'demo',
					Status: 'running(1)',
					ConfigFiles: '/stacks/demo/compose.yaml',
					Reason: ''
				}
			])
		);
	try {
		const { projects } = await refreshProjectsFromServer(ui);
		const [broken, demo] = projects;
		assert.equal(broken?.statusLabel, 'error');
		assert.equal(broken?.configError, 'service "web" depends on undefined service "db"');
		assert.equal(broken?.path, '/stacks/broken/compose.yaml');
		assert.equal(demo?.state, 'running');
		// The key is present so refreshed snapshots clear a fixed error.
		assert(Object.hasOwn(demo ?? {}, 'configError'));
		assert.equal(demo?.configError, undefined);
	} finally {
		globalThis.fetch = originalFetch;
	}
});
