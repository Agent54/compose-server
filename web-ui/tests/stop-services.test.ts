import { strict as assert } from 'node:assert';
import { test } from 'node:test';

import { removeServices, stopProjectWatch, stopServices } from '../src/lib/central/api.ts';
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
const project = { id: 'demo', path: '/work/compose.yaml' };

test('removing a service delegates watch coordination to the backend without pre-deleting project watches', async () => {
	const originalFetch = globalThis.fetch;
	const requests: Array<{ url: string; method?: string; body?: unknown }> = [];
	globalThis.fetch = (input, init) => {
		requests.push({
			url: String(input),
			method: init?.method,
			...(init?.body ? { body: JSON.parse(String(init.body)) } : {})
		});
		return Promise.resolve(Response.json({ ok: true }));
	};
	try {
		await removeServices(ui, project, ['deleted-web']);
		assert.deepEqual(requests, [
			{
				url: 'http://127.0.0.1:8094/v1.24/rm/demo',
				method: 'POST',
				body: { path: '/work/compose.yaml', force: true, stop: true, services: ['deleted-web'] }
			}
		]);
	} finally {
		globalThis.fetch = originalFetch;
	}
});

test('stopping a single service does not delete unrelated project watches on the client', async () => {
	const originalFetch = globalThis.fetch;
	const requests: Array<{ url: string; method: string | undefined; body?: unknown }> = [];
	globalThis.fetch = (input, init) => {
		requests.push({
			url: String(input),
			method: init?.method,
			...(init?.body ? { body: JSON.parse(String(init.body)) } : {})
		});
		return Promise.resolve(Response.json({ ok: true }));
	};

	try {
		await stopServices(ui, project, ['database']);
		assert.deepEqual(requests, [
			{
				url: 'http://127.0.0.1:8094/v1.24/stop/demo',
				method: 'POST',
				body: { path: '/work/compose.yaml', services: ['database'] }
			}
		]);
	} finally {
		globalThis.fetch = originalFetch;
	}
});

test('stopping a whole project sends a single /stop request', async () => {
	const originalFetch = globalThis.fetch;
	let stopBody: unknown;
	globalThis.fetch = (_, init) => {
		stopBody = JSON.parse(String(init?.body));
		return Promise.resolve(Response.json({ ok: true }));
	};

	try {
		await stopServices(ui, project);
		assert.deepEqual(stopBody, { path: '/work/compose.yaml' });
	} finally {
		globalThis.fetch = originalFetch;
	}
});

test('stop failures preserve the server error message', async () => {
	const originalFetch = globalThis.fetch;
	globalThis.fetch = () =>
		Promise.resolve(Response.json({ message: 'Container did not stop' }, { status: 500 }));

	try {
		await assert.rejects(stopServices(ui, project, ['web']), /Container did not stop/);
	} finally {
		globalThis.fetch = originalFetch;
	}
});

test('stopping watch supports whole-project and service-scoped DELETE requests', async () => {
	const originalFetch = globalThis.fetch;
	const requests: Array<{ url: string; method?: string; body?: unknown }> = [];
	globalThis.fetch = (input, init) => {
		requests.push({ url: String(input), method: init?.method, body: init?.body });
		return Promise.resolve(Response.json({ ok: true }));
	};

	try {
		await stopProjectWatch(ui, { id: 'demo/web' });
		await stopProjectWatch(ui, { id: 'demo' }, ['frontend']);
		assert.deepEqual(requests, [
			{ url: 'http://127.0.0.1:8094/v1.24/watch/demo%2Fweb', method: 'DELETE', body: undefined },
			{
				url: 'http://127.0.0.1:8094/v1.24/watch/demo?service=frontend',
				method: 'DELETE',
				body: undefined
			}
		]);
	} finally {
		globalThis.fetch = originalFetch;
	}
});
