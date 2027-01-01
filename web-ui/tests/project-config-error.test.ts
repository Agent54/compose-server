import { strict as assert } from 'node:assert';
import { test } from 'node:test';

import { loadServiceSnapshots, refreshProjectsFromServer, restartServices, startServices } from '../src/lib/central/api.ts';
import { getProjectActions, getServiceActions } from '../src/lib/central/service-actions.ts';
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

test('a failed /ps affects only its project and clears on the next successful refresh', async () => {
	const originalFetch = globalThis.fetch;
	const projects = [
		{ id: 'darc', path: '/stacks/darc/compose.yaml' },
		{ id: 'demo', path: '/stacks/demo/compose.yaml' }
	];
	let fail = true;
	globalThis.fetch = async (input) => {
		if (fail && String(input).includes('/ps/darc?')) {
			return new Response('project "renamed" does not match requested project "darc"', { status: 400 });
		}
		return Response.json([{ ID: 'abc', Service: 'web', State: 'running' }]);
	};
	try {
		const [darc, demo] = await loadServiceSnapshots(ui, projects);
		assert.match(darc.error ?? '', /Loading \/ps for darc failed \(400/);
		assert.equal(darc.services, undefined);
		assert.equal(demo.error, undefined);
		assert.equal(demo.services?.[0]?.projectId, 'demo');
		fail = false;
		const [recovered] = await loadServiceSnapshots(ui, projects);
		assert.equal(recovered.error, undefined);
		assert.equal(recovered.services?.[0]?.projectId, 'darc');
	} finally {
		globalThis.fetch = originalFetch;
	}
});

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

test('a renamed project uses only existing containers and can stop an existing watch', async () => {
	const originalFetch = globalThis.fetch;
	const requests: string[] = [];
	globalThis.fetch = async (input) => {
		const url = new URL(String(input));
		requests.push(url.pathname + url.search);
		if (url.pathname.endsWith('/ls')) {
			return Response.json([{ Name: 'old', ConfigFiles: '/repo/compose.yaml', Status: 'exited(1)', containersOnly: true }]);
		}
		return Response.json([]);
	};
	try {
		const { projects: [project] } = await refreshProjectsFromServer(ui);
		assert.equal(getProjectActions(project).start.kind, 'enabled');
		assert.equal(getProjectActions(project).watch.kind, 'blocked');
		assert.equal(getServiceActions(project, { serviceName: 'web', state: 'exited' }).watch.kind, 'blocked');
		assert.equal(getProjectActions({ ...project, watches: [{}] }).watch.kind, 'stop');
		const [result] = await loadServiceSnapshots(ui, [project]);
		assert.deepEqual(result.services, []);
		await startServices(ui, project);
		await restartServices(ui, project, ['web']);
		assert.deepEqual(requests, [
			'/v1.24/ls?all=true', '/v1.24/ps/old?all=true&containersOnly=true',
			'/v1.24/start/old', '/v1.24/restart/old'
		]);
	} finally {
		globalThis.fetch = originalFetch;
	}
});
