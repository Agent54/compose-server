import { strict as assert } from 'node:assert';
import { test } from 'node:test';
import { splitMiddleEllipsis } from '../src/lib/central/middle-ellipsis.ts';

test('splitMiddleEllipsis preserves exact text when reassembled', () => {
	const samples = [
		'',
		'short',
		'1234567',
		'12345678',
		'/Users/jan/Dev/xe/stacks/darc-worker/compose.yaml',
		'/a/b/docker-compose.override.production.environment.yaml',
		'Build #1234567890 · frontend, backend, worker',
		'Build #42 · web',
		'🚀/alpha/beta/gamma/compose.yaml'
	];

	for (const sample of samples) {
		const { start, end } = splitMiddleEllipsis(sample);
		assert.equal(start + end, sample);
	}
});

test('splitMiddleEllipsis keeps short strings intact without splitting', () => {
	assert.deepEqual(splitMiddleEllipsis('web'), { start: 'web', end: '' });
	assert.deepEqual(splitMiddleEllipsis('1234567'), { start: '1234567', end: '' });
});

test('splitMiddleEllipsis keeps the final path segment as suffix for compose paths', () => {
	assert.deepEqual(splitMiddleEllipsis('/Users/jan/Dev/xe/stacks/darc-worker/compose.yaml'), {
		start: '/Users/jan/Dev/xe/stacks/darc-worker',
		end: '/compose.yaml'
	});
});

test('splitMiddleEllipsis splits long non-path build titles in the middle', () => {
	const title = 'Build #1234567890 · frontend, backend, worker';
	const { start, end } = splitMiddleEllipsis(title);
	assert(start.length > 0);
	assert(end.length > 0);
	assert(end.length <= 18);
	assert.equal(start + end, title);
});
