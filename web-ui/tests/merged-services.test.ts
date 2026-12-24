import { strict as assert } from 'node:assert';
import { test } from 'node:test';
import { loadBuilds, startProject } from '../src/lib/central/api.ts';
import { buildTitle, latestBuildFailure, mergeBuilds } from '../src/lib/central/build-state.ts';
import {
	composeActionPath,
	getProjectActions,
	getServiceActions,
	isProjectWatchActive,
	isServiceIndependentlyWatched,
	isServiceWatched,
	projectWatchAction,
	serviceWatchAction,
	serviceWatchCoverage
} from '../src/lib/central/service-actions.ts';
import { servicePendingStatus } from '../src/lib/central/service-state.ts';
import type { ComposeBuild, UiState } from '../src/lib/central/types.ts';

const project = {
	path: '/stacks/darc/compose.yaml,/stacks/code/compose.yaml,/stacks/darc/compose.override.yaml'
};
const service = {
	id: 'darc:vscode',
	projectId: 'darc',
	projectName: 'darc',
	serviceName: 'vscode',
	state: 'uncreated' as const,
	composePath: '/stacks/code/compose.yaml,/stacks/code/compose.override.yaml'
};
const build: ComposeBuild = {
	id: '2',
	projectId: 'darc',
	projectName: 'darc',
	serviceNames: ['vscode'],
	status: 'running',
	startedAt: '2026-10-22T00:00:00Z',
	finishedAt: null,
	success: null,
	streamUrl: '/builds/2/stream'
};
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

test('actions address the single ordered file list of a project, not the path recorded on a container', () => {
	assert.equal(composeActionPath(project), project.path);
	// A container keeps the path it was created from after its folder moved.
	assert.equal(composeActionPath(project, service), project.path);
	assert.equal(composeActionPath({ path: '' }), '');
	assert.equal(composeActionPath({ path: '' }, service), service.composePath);
});

test('watch scopes and unified action availability stay consistent across all service and project actions', () => {
	const projectWatch = { name: 'shop', state: 'running' as const, statusLabel: 'running(1)', watches: [{}] };
	assert.equal(isProjectWatchActive(projectWatch), true);
	assert.equal(isServiceWatched(projectWatch, 'web'), true);
	assert.equal(isServiceIndependentlyWatched(projectWatch, 'web'), false);
	assert.deepEqual(serviceWatchCoverage(projectWatch, 'web'), { kind: 'project' });
	assert.equal(serviceWatchAction(projectWatch, 'web').kind, 'blocked');
	assert.deepEqual(projectWatchAction(projectWatch), {
		kind: 'stop',
		label: 'Stop watching shop'
	});

	const runningUnderProjectWatch = getServiceActions(projectWatch, {
		serviceName: 'web',
		state: 'running'
	});
	assert.equal(runningUnderProjectWatch.start.kind, 'hidden');
	assert.equal(runningUnderProjectWatch.primary.operation, 'stop');
	assert.equal(runningUnderProjectWatch.restart.kind, 'disabled');
	assert.equal(runningUnderProjectWatch.pause.kind, 'disabled');
	assert.equal(runningUnderProjectWatch.unpause.kind, 'hidden');
	assert.equal(runningUnderProjectWatch.startWithoutRebuild.kind, 'hidden');
	assert.equal(runningUnderProjectWatch.stop.kind, 'enabled');
	assert.match(runningUnderProjectWatch.stop.label, /also stops shop project watch/i);
	assert.match(runningUnderProjectWatch.removeConfirmMessage, /also stop the shop project watch/i);

	const exitedUnderProjectWatch = getServiceActions(projectWatch, {
		serviceName: 'web',
		state: 'exited'
	});
	assert.equal(exitedUnderProjectWatch.primary.operation, 'start');
	assert.equal(exitedUnderProjectWatch.start.kind, 'disabled');
	assert.equal(exitedUnderProjectWatch.primary.kind, 'disabled');

	const pausedUnderProjectWatch = getServiceActions(projectWatch, {
		serviceName: 'web',
		state: 'paused'
	});
	assert.equal(pausedUnderProjectWatch.unpause.kind, 'disabled');

	// A mixed project (one running, one exited) allows explicit Start and Stop independently.
	const mixedUnwatched = getProjectActions({
		name: 'shop', state: 'running', statusLabel: 'exited(1), running(1)', watches: []
	});
	assert.equal(mixedUnwatched.primary.operation, 'stop');
	assert.equal(mixedUnwatched.start.kind, 'enabled');
	assert.equal(mixedUnwatched.stop.kind, 'enabled');
	assert.equal(mixedUnwatched.start.label, 'Start shop');
	assert.equal(mixedUnwatched.stop.label, 'Stop shop');
	assert.equal(mixedUnwatched.removeConfirmMessage, 'Remove project shop containers?');

	const projectUnderProjectWatch = getProjectActions({ ...projectWatch, statusLabel: 'running(1)' });
	assert.equal(projectUnderProjectWatch.restart.kind, 'enabled');
	assert.equal(projectUnderProjectWatch.pause.kind, 'disabled');
	assert.equal(projectUnderProjectWatch.unpause.kind, 'hidden');
	assert.match(
		projectUnderProjectWatch.removeConfirmMessage,
		/also stop all active watches in shop/i
	);

	const groupedWatch = {
		name: 'shop',
		state: 'running' as const,
		statusLabel: 'running(1)',
		watches: [{ services: ['db', 'web'] }]
	};
	assert.equal(isProjectWatchActive(groupedWatch), false);
	assert.equal(isServiceWatched(groupedWatch, 'web'), true);
	assert.equal(isServiceIndependentlyWatched(groupedWatch, 'web'), false);
	assert.deepEqual(serviceWatchCoverage(groupedWatch, 'web'), {
		kind: 'group',
		services: ['db', 'web']
	});
	const groupedActions = getServiceActions(groupedWatch, { serviceName: 'web', state: 'running' });
	assert.equal(groupedActions.watch.kind, 'blocked');
	assert.equal(groupedActions.restart.kind, 'disabled');
	assert.equal(groupedActions.pause.kind, 'disabled');
	assert.equal(groupedActions.stop.kind, 'enabled');
	assert.match(groupedActions.stop.label, /also stops db, web watch/);
	assert.match(groupedActions.removeConfirmMessage, /also stop the db, web watch/);
	assert.equal(getProjectActions({ ...groupedWatch, statusLabel: 'running(1)' }).restart.kind, 'disabled');

	const serviceWatches = {
		name: 'shop',
		state: 'running' as const,
		statusLabel: 'running(1)',
		watches: [{ services: ['db'] }, { services: ['web'] }]
	};
	assert.equal(isProjectWatchActive(serviceWatches), false);
	assert.equal(isServiceWatched(serviceWatches, 'web'), true);
	assert.equal(isServiceIndependentlyWatched(serviceWatches, 'web'), true);
	const independentRunning = getServiceActions(serviceWatches, {
		serviceName: 'web',
		state: 'running'
	});
	assert.equal(independentRunning.watch.kind, 'stop');
	assert.equal(independentRunning.restart.kind, 'enabled');
	assert.equal(independentRunning.pause.kind, 'disabled');
	assert.equal(independentRunning.stop.kind, 'enabled');
	assert.match(independentRunning.stop.label, /stops watch/);
	assert.match(independentRunning.removeConfirmMessage, /also stop watching web/);
	const independentExited = getServiceActions(serviceWatches, {
		serviceName: 'web',
		state: 'exited'
	});
	assert.equal(independentExited.start.kind, 'disabled');
	const independentUncreated = getServiceActions(serviceWatches, {
		serviceName: 'web',
		state: 'uncreated'
	});
	assert.equal(independentUncreated.start.kind, 'enabled');

	const unwatchedSibling = getServiceActions(serviceWatches, {
		serviceName: 'worker',
		state: 'running'
	});
	assert.equal(unwatchedSibling.watch.kind, 'start');
	assert.equal(unwatchedSibling.restart.kind, 'enabled');
	assert.equal(unwatchedSibling.pause.kind, 'enabled');
	assert.equal(unwatchedSibling.removeConfirmMessage, 'Remove service worker containers?');
	assert.equal(getProjectActions({ ...serviceWatches, statusLabel: 'running(1)' }).restart.kind, 'disabled');
	assert.equal(getProjectActions({ ...serviceWatches, statusLabel: 'stopped(1)' }).start.kind, 'disabled');

	const noWatch = { name: 'shop', state: 'stopped' as const, watches: [] };
	assert.equal(isServiceWatched(noWatch, 'frontend'), false);
	const idleService = getServiceActions(noWatch, { serviceName: 'frontend', state: 'exited' });
	assert.equal(idleService.watch.kind, 'start');
	assert.equal(idleService.start.kind, 'enabled');
	assert.equal(idleService.pause.kind, 'hidden');
	assert.equal(getProjectActions({ ...noWatch, statusLabel: 'running(1)' }).restart.kind, 'enabled');
	assert.equal(getProjectActions({ ...noWatch, statusLabel: 'running(1)' }).pause.kind, 'enabled');
});

test('project actions preserve the states present in mixed /ls results', () => {
	const actionsFor = (statusLabel: string) =>
		getProjectActions({ name: 'shop', state: 'stopped', statusLabel, watches: [] });
	for (const [status, primary, enabled] of [
		['exited(1), running(1)', 'stop', ['start', 'stop', 'restart', 'pause']],
		['exited(1), paused(1)', 'stop', ['start', 'stop', 'restart', 'unpause']],
		['created(1), exited(1)', 'start', ['start']],
		['paused(1), running(1)', 'stop', ['stop', 'restart', 'pause', 'unpause']],
		['exited(2), running(0)', 'start', ['start']]
	] as const) {
		const actions = actionsFor(status);
		assert.equal(actions.primary.operation, primary, status);
		const keys = ['start', 'stop', 'restart', 'pause', 'unpause'] as const;
		assert.deepEqual(keys.filter((key) => actions[key].kind === 'enabled'), enabled, status);
	}
});

test('a parent start animates every merged child and a child start stays scoped', () => {
	const sibling = { ...service, id: 'darc:main', serviceName: 'darc' };
	for (const kind of ['start', 'up-no-build', 'watching', 'stop', 'remove', 'restart']) {
		for (const child of [service, sibling]) {
			assert.ok(servicePendingStatus(child, [], [{ kind, projectId: 'darc' }]));
		}
		assert.ok(
			servicePendingStatus(service, [], [{ kind, projectId: 'darc', serviceId: service.id }])
		);
		assert.equal(
			servicePendingStatus(sibling, [], [{ kind, projectId: 'darc', serviceId: service.id }]),
			''
		);
		assert.equal(servicePendingStatus(service, [], [{ kind, projectId: 'elsewhere' }]), '');
	}
});

test('watch startup submits the single project path with watch enabled', async () => {
	const requests: Record<string, unknown>[] = [];
	const originalFetch = globalThis.fetch;
	globalThis.fetch = (_, init) => {
		requests.push(JSON.parse(String(init?.body)));
		return Promise.resolve(Response.json({ watching: true, watchUrl: '/watch/darc' }));
	};
	try {
		const path = composeActionPath(project);
		await startProject(ui, { project: 'darc', path, watch: true });
		assert.equal(requests[0].project, 'darc');
		assert.equal(requests.length, 1);
		assert.equal(requests[0].path, project.path);
		assert.equal(requests[0].watch, true);
	} finally {
		globalThis.fetch = originalFetch;
	}
});

test('build animation survives polling and clears on failure or success', () => {
	assert.equal(servicePendingStatus(service, [build]), 'building');
	assert.equal(servicePendingStatus({ ...service, serviceName: 'darc' }, [build]), '');
	assert.equal(
		servicePendingStatus(service, [{ ...build, projectId: 'other', projectName: 'other' }]),
		''
	);
	for (const status of ['failed', 'succeeded'] as const) {
		assert.equal(servicePendingStatus(service, [{ ...build, status }]), '');
	}
	assert.equal(
		servicePendingStatus(service, [{ ...build, serviceNames: ['darc', 'vscode'] }]),
		'building'
	);
});

test('build failures and recovery apply to all named services without hiding sibling failures', () => {
	const target = { id: 'darc', name: 'darc' };
	const failed = { ...build, status: 'failed' as const, serviceNames: ['darc', 'vscode'] };
	const recovered = {
		...build,
		id: '3',
		status: 'succeeded' as const,
		serviceNames: ['darc'],
		startedAt: '2026-10-22T00:01:00Z'
	};
	assert.equal(latestBuildFailure([failed, recovered], target), failed);
	assert.equal(latestBuildFailure([failed, recovered], target, { serviceName: 'darc' }), undefined);
	assert.equal(latestBuildFailure([failed, recovered], target, service), failed);
	assert.equal(
		latestBuildFailure([failed, recovered], target, { serviceName: 'unrelated' }),
		undefined
	);
	assert.equal(
		latestBuildFailure([failed, { ...recovered, serviceNames: ['darc', 'vscode'] }], target),
		undefined
	);
});

test('build titles show the container service, including failure history after a reload', async () => {
	const originalFetch = globalThis.fetch;
	globalThis.fetch = () =>
		Promise.resolve(
			Response.json([
				{ id: '1', project: 'darc', services: ['darc'], success: true },
				{ id: '2', project: 'darc', services: ['vscode'], success: false }
			])
		);
	try {
		const builds = await loadBuilds(ui);
		assert.equal(buildTitle(builds[0]), 'darc / darc build #1');
		assert.equal(buildTitle(builds[1]), 'darc / vscode build #2');
		assert.equal(builds[1].serviceName, 'vscode');
		assert.equal(builds[1].status, 'failed');
		assert.equal(
			buildTitle({ ...build, serviceNames: ['darc', 'vscode'] }),
			'darc / darc, vscode build #2'
		);
		assert.equal(buildTitle({ ...build, serviceNames: undefined }), 'darc build #2');
		const [merged] = mergeBuilds(
			[{ ...build, targetName: 'darc', serviceNames: undefined }],
			[builds[1]]
		);
		assert.equal(buildTitle(merged), 'darc / vscode build #2');
	} finally {
		globalThis.fetch = originalFetch;
	}
});

test('starting a project sends one request and a service start stays scoped', async () => {
	const requests: Record<string, unknown>[] = [];
	const originalFetch = globalThis.fetch;
	globalThis.fetch = (_, init) => {
		requests.push(JSON.parse(String(init?.body)));
		return Promise.resolve(Response.json({ buildId: String(requests.length) }));
	};
	try {
		const path = composeActionPath(project);
		await startProject(ui, { project: 'darc', path, watch: false });
		assert.equal(requests[0].path, path);
		assert.equal(requests.length, 1);
		assert.equal(requests[0].removeOrphans, true);
		assert.ok(requests.every((request) => request.build === true && !request.services));
		await startProject(ui, {
			project: 'darc',
			path,
			watch: false,
			services: ['vscode'],
			removeOrphans: false
		});
		assert.deepEqual(requests[1].services, ['vscode']);
		assert.equal(requests[1].removeOrphans, false);
	} finally {
		globalThis.fetch = originalFetch;
	}
});
