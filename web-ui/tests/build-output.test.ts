import { strict as assert } from 'node:assert';
import { test } from 'node:test';
import { mergeBuilds, latestBuildFailure } from '../src/lib/central/build-state.ts';
import {
	buildCompletion,
	parseOutputMessage,
	readBuildOutput,
	readMultiplexedBuildStream,
	StreamHttpError
} from '../src/lib/central/output-stream.ts';
import { allBuildsStreamUrl, startProject } from '../src/lib/central/api.ts';
import type { ComposeBuild, UiState } from '../src/lib/central/types.ts';

const project = { id: 'project-id', name: 'app' };
const build: ComposeBuild = {
	id: '1',
	projectId: project.id,
	projectName: project.name,
	kind: 'build',
	status: 'failed',
	success: false,
	startedAt: '2026-09-15T00:00:00Z',
	finishedAt: '2026-09-15T00:01:00Z',
	streamUrl: '/builds/1/stream'
};
const finished = { source: 'Compose', stream: 'status', message: 'Build failed' };

test('failed history survives missing/stale polls and keeps service identity', () => {
	const local = { ...build, serviceName: 'web', targetName: 'web' };
	assert.deepEqual(mergeBuilds([local], []), [local]);
	const [merged] = mergeBuilds(
		[local],
		[{ ...build, projectId: 'app', status: 'running', success: null, finishedAt: null }]
	);
	assert.equal(merged.status, 'failed');
	assert.equal(merged.projectId, project.id);
	assert.equal(merged.serviceName, 'web');
	assert.equal(latestBuildFailure([merged], project)?.id, '1');
});

test('a newer build clears the warning only for its target, retaining failed history', () => {
	const failed = { ...build, serviceName: 'web' };
	const newer = {
		...build,
		id: '2',
		serviceName: 'db',
		status: 'succeeded' as const,
		startedAt: '2026-09-15T00:02:00Z'
	};
	assert.equal(latestBuildFailure([failed, newer], project)?.id, '1');
	assert.equal(latestBuildFailure([failed, newer], project, { serviceName: 'db' }), undefined);
	assert.equal(latestBuildFailure([failed, { ...newer, serviceName: 'web' }], project), undefined);
	assert.equal(
		latestBuildFailure([failed, { ...newer, serviceName: undefined }], project),
		undefined
	);
	assert.equal(latestBuildFailure([failed], { id: 'elsewhere', name: 'elsewhere' }), undefined);
});

test('project-level failures do not mark sibling services as failed', () => {
	for (const kind of ['build', 'watch'] as const) {
		const failed = { ...build, kind };
		assert.equal(latestBuildFailure([failed], project), failed);
		for (const serviceName of ['web', 'db']) {
			assert.equal(latestBuildFailure([failed], project, { serviceName }), undefined);
		}
	}
});

test('a failed project build preserves known service failures without spreading them', () => {
	const failedService = { ...build, serviceName: 'web' };
	const failedProject = { ...build, id: '2', startedAt: '2026-09-15T00:02:00Z' };
	const history = [failedService, failedProject];
	assert.equal(latestBuildFailure(history, project), failedProject);
	assert.equal(latestBuildFailure(history, project, { serviceName: 'web' }), failedService);
	assert.equal(latestBuildFailure(history, project, { serviceName: 'db' }), undefined);
	assert.equal(latestBuildFailure([failedService], project, { serviceName: 'db' }), undefined);
});

test('project-level success or retry clears a known service failure', () => {
	const failedService = { ...build, serviceName: 'web' };
	for (const status of ['succeeded', 'running'] as const) {
		const newer = { ...build, id: '2', status, startedAt: '2026-09-15T00:02:00Z' };
		assert.equal(
			latestBuildFailure([failedService, newer], project, { serviceName: 'web' }),
			undefined
		);
	}
});

test('a reused build ID after server restart does not inherit the old failure or target', () => {
	const previous = { ...build, serviceName: 'web' };
	const incoming = {
		...build,
		projectId: 'other',
		projectName: 'other',
		startedAt: '2026-09-15T02:00:00Z',
		status: 'running' as const,
		success: null,
		finishedAt: null
	};
	assert.deepEqual(mergeBuilds([previous], [incoming]), [incoming]);
	const newSnapshot = { ...incoming, serverStartedAt: incoming.startedAt };
	assert.deepEqual(
		mergeBuilds(
			[{ ...previous, serverStartedAt: previous.startedAt, finishedAt: '2026-09-15T03:00:00Z' }],
			[newSnapshot]
		),
		[newSnapshot]
	);
});

test('only the server terminal status determines build success or failure', () => {
	assert.equal(buildCompletion(finished), 'failed');
	assert.equal(buildCompletion({ ...finished, message: 'Build completed' }), 'succeeded');
	assert.equal(buildCompletion({ ...finished, stream: 'stdout' }), undefined);
	assert.equal(buildCompletion({ ...finished, source: 'web' }), undefined);
	assert.equal(
		buildCompletion({ ...finished, message: 'service(s) successfully built' }),
		undefined
	);
	assert.deepEqual(parseOutputMessage('  compiler diagnostic'), {
		message: '  compiler diagnostic'
	});
	assert.deepEqual(parseOutputMessage('{broken JSON'), { message: '{broken JSON' });
});

async function withResponse(response: Response, run: () => Promise<void>) {
	const original = globalThis.fetch;
	globalThis.fetch = async () => response;
	try {
		await run();
	} finally {
		globalThis.fetch = original;
	}
}

function streamResponse(text: string, splitBytes = 1) {
	const bytes = new TextEncoder().encode(text);
	return new Response(
		new ReadableStream({
			start(controller) {
				for (let i = 0; i < bytes.length; i += splitBytes)
					controller.enqueue(bytes.slice(i, i + splitBytes));
				controller.close();
			}
		}),
		{ headers: { 'content-type': 'text/event-stream' } }
	);
}

test('completed failure replays all output across UTF-8/CRLF boundaries, without losing repeats', async () => {
	const output =
		': keepalive\r\nevent: message\r\ndata: {"message":"  실패 🚨","stream":"stderr"}\r\n\r\n' +
		'data: repeated\n\ndata: repeated\n\ndata: {"message":\ndata: "multi-line JSON"}\n\n' +
		`data: ${JSON.stringify(finished)}`;
	await withResponse(streamResponse(output), async () => {
		const seen: string[] = [];
		const messages = await readBuildOutput(
			'http://test/build',
			new AbortController().signal,
			(message) => seen.push(message.message)
		);
		assert.deepEqual(seen, [
			'  실패 🚨',
			'repeated',
			'repeated',
			'multi-line JSON',
			'Build failed'
		]);
		assert.equal(messages.length, 5);
	});
});

test('disconnects expose partial output and fail instead of silently marking it complete', async () => {
	await withResponse(streamResponse('data: compiler error\n\n'), async () => {
		const seen: string[] = [];
		await assert.rejects(
			readBuildOutput('http://test/build', new AbortController().signal, (message) =>
				seen.push(message.message)
			),
			/disconnected before completion/
		);
		assert.deepEqual(seen, ['compiler error']);
	});
});

test('HTTP and invalid stream responses retain the reason for the UI', async () => {
	await withResponse(new Response('build history expired', { status: 404 }), async () => {
		await assert.rejects(
			readBuildOutput('http://test/build', new AbortController().signal, () => {}),
			/404.*build history expired/
		);
	});
	await withResponse(new Response('<html>Proxy error</html>'), async () => {
		await assert.rejects(
			readBuildOutput('http://test/build', new AbortController().signal, () => {}),
			/did not return a build output stream/
		);
	});
});

test('reader failures keep already delivered diagnostics', async () => {
	let pulled = false;
	const response = new Response(
		new ReadableStream({
			pull(controller) {
				if (pulled) controller.error(new Error('connection reset'));
				else {
					pulled = true;
					controller.enqueue(new TextEncoder().encode('data: last diagnostic\n\n'));
				}
			}
		}),
		{ headers: { 'content-type': 'text/event-stream' } }
	);
	await withResponse(response, async () => {
		const seen: string[] = [];
		await assert.rejects(
			readBuildOutput('http://test/build', new AbortController().signal, (message) =>
				seen.push(message.message)
			),
			/connection reset/
		);
		assert.deepEqual(seen, ['last diagnostic']);
	});
});

test('multiplexed build stream demultiplexes interleaved builds and reports 404 status', async () => {
	const output =
		'data: {"buildId":"1","project":"alpha","message":"alpha step 1"}\n\n' +
		'data: {"buildId":"2","project":"beta","message":"beta step 1"}\n\n' +
		'data: {"buildId":"1","project":"alpha","stream":"status","source":"Compose","message":"Build completed"}\n\n';
	const controller = new AbortController();
	await withResponse(streamResponse(output, 7), async () => {
		const seen: Array<{ buildId?: string; message: string }> = [];
		await assert.rejects(
			readMultiplexedBuildStream('http://test/builds/stream', controller.signal, (message) => {
				seen.push({ buildId: message.buildId, message: message.message });
			}),
			/disconnected/
		);
		assert.deepEqual(seen, [
			{ buildId: '1', message: 'alpha step 1' },
			{ buildId: '2', message: 'beta step 1' },
			{ buildId: '1', message: 'Build completed' }
		]);
	});

	await withResponse(new Response('not found', { status: 404 }), async () => {
		await assert.rejects(
			readMultiplexedBuildStream('http://test/builds/stream', new AbortController().signal, () => {}),
			(error: unknown) => error instanceof StreamHttpError && error.status === 404
		);
	});
});

test('startProject sends async option and detects 202 Accepted vs 200 OK', async () => {
	const ui = {
		id: 'app',
		serverUrl: 'https://compose-ui.localhost',
		apiVersion: '1.24'
	} as UiState;
	assert.equal(allBuildsStreamUrl(ui), 'https://compose-ui.localhost/v1.24/builds/stream');

	const original = globalThis.fetch;
	let sentBody: Record<string, unknown> | undefined;
	try {
		globalThis.fetch = async (_input, init) => {
			sentBody = JSON.parse(String(init?.body ?? '{}')) as Record<string, unknown>;
			return Response.json(
				{ ok: true, buildId: '42', buildUrl: '/builds/42/stream' },
				{ status: 202 }
			);
		};
		const asyncResult = await startProject(ui, {
			project: 'app',
			path: '/srv/app/compose.yaml',
			watch: false,
			services: ['web'],
			async: true
		});
		assert.equal(sentBody?.async, true);
		assert.equal(asyncResult.accepted, true);
		assert.equal(asyncResult.buildId, '42');

		globalThis.fetch = async () =>
			Response.json({ ok: true, buildId: '43', buildUrl: '/builds/43/stream' }, { status: 200 });
		const syncResult = await startProject(ui, {
			project: 'app',
			path: '/srv/app/compose.yaml',
			watch: false,
			services: ['web'],
			async: true
		});
		assert.equal(syncResult.accepted, false);
		assert.equal(syncResult.buildId, '43');
	} finally {
		globalThis.fetch = original;
	}
});
