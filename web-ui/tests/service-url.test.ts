import { strict as assert } from 'node:assert';
import { test } from 'node:test';
import {
	composeServiceLink,
	composeServiceRoute,
	composeServiceUrl
} from '../src/lib/central/api.ts';

test('SSR service URLs are project-qualified and protocol-relative for HTTP services', () => {
	assert.equal(
		composeServiceUrl({ serviceName: 'web', projectName: 'demo' }),
		'//web_demo.localhost/'
	);
	assert.equal(
		composeServiceUrl({ serviceName: 'web', projectName: 'demo', replica: '2' }),
		'//web_demo_2.localhost/'
	);
	assert.equal(
		composeServiceUrl({ serviceName: 'WEB', projectName: 'DEMO', replica: '1' }),
		'//web_demo.localhost/'
	);
});

test('composeServiceRoute preserves app protocols and published ports from /ps', () => {
	for (const appProtocol of ['https', 'postgres']) {
		const route = composeServiceRoute({
			ConfiguredTargetPort: 5432,
			AppProtocol: appProtocol,
			Publishers: [{ TargetPort: 5432, PublishedPort: 5194, Protocol: 'tcp' }]
		});
		assert.deepEqual(route, { appProtocol, publishedPort: 5194 });
	}
});

test('HTTPS front-door origin routes HTTP services via *.app.localhost and flags unsupported protocols', () => {
	const httpsOrigin = { protocol: 'https:', hostname: 'localhost', port: '5194', pathname: '/' };
	assert.deepEqual(composeServiceLink({ serviceName: 'web', projectName: 'demo' }, httpsOrigin), {
		url: 'https://web_demo.app.localhost:5194/'
	});
	assert.deepEqual(
		composeServiceLink(
			{ serviceName: 'web', projectName: 'demo', appProtocol: 'http' },
			{ protocol: 'https:', hostname: 'compose.app.localhost', port: '5194', pathname: '/webui/' }
		),
		{ url: 'https://web_demo.app.localhost:5194/' }
	);
	const unsupported = composeServiceLink(
		{ serviceName: 'darc', projectName: 'darc', appProtocol: 'https', publishedPort: 5194 },
		httpsOrigin
	);
	assert.equal(unsupported.url, undefined);
	assert.match(unsupported.unsupportedReason ?? '', /https.*not supported/i);
});

test('HTTP localhost router origin routes HTTP services via *.localhost and flags unsupported protocols', () => {
	const routerOrigin = { protocol: 'http:', hostname: 'localhost', port: '5196', pathname: '/' };
	assert.deepEqual(composeServiceLink({ serviceName: 'web', projectName: 'demo' }, routerOrigin), {
		url: 'http://web_demo.localhost:5196/'
	});
	assert.deepEqual(
		composeServiceLink(
			{ serviceName: 'web', projectName: 'demo' },
			{ protocol: 'http:', hostname: 'compose.localhost', port: '5196', pathname: '/' }
		),
		{ url: 'http://web_demo.localhost:5196/' }
	);
	const unsupported = composeServiceLink(
		{ serviceName: 'darc', projectName: 'darc', appProtocol: 'https', publishedPort: 5194 },
		routerOrigin
	);
	assert.equal(unsupported.url, undefined);
	assert.match(unsupported.unsupportedReason ?? '', /https.*not supported/i);
});

test('direct compose serve / socket origin links to published host ports over HTTP and HTTPS', () => {
	const directIp = { protocol: 'http:', hostname: '127.0.0.1', port: '8094', pathname: '/webui/' };
	const directHttpsIp = {
		protocol: 'https:',
		hostname: '127.0.0.1',
		port: '8094',
		pathname: '/webui/'
	};
	assert.deepEqual(
		composeServiceLink({ serviceName: 'web', projectName: 'demo', publishedPort: 3000 }, directIp),
		{ url: 'http://127.0.0.1:3000/' }
	);
	assert.deepEqual(
		composeServiceLink(
			{ serviceName: 'web', projectName: 'demo', publishedPort: 3000 },
			directHttpsIp
		),
		{ url: 'http://127.0.0.1:3000/' }
	);
	assert.deepEqual(
		composeServiceLink(
			{ serviceName: 'web', projectName: 'demo', publishedPort: 3000 },
			{ protocol: 'https:', hostname: 'localhost', port: '8094', pathname: '/webui/' }
		),
		{ url: 'http://localhost:3000/' }
	);
	assert.deepEqual(
		composeServiceLink(
			{ serviceName: 'darc', projectName: 'darc', appProtocol: 'https', publishedPort: 5194 },
			directIp
		),
		{ url: 'https://127.0.0.1:5194/' }
	);
	assert.deepEqual(
		composeServiceLink(
			{ serviceName: 'web', projectName: 'demo', publishedPort: 3000 },
			{ protocol: 'http:', hostname: 'localhost', port: '8094', pathname: '/webui/' }
		),
		{ url: 'http://localhost:3000/' }
	);
	const noPublished = composeServiceLink({ serviceName: 'web', projectName: 'demo' }, directIp);
	assert.equal(noPublished.url, undefined);
	assert.match(noPublished.unsupportedReason ?? '', /No published host port/i);
});

test('direct compose serve uses Docker-assigned host ports and flags mismatched targets', () => {
	const directIp = { protocol: 'http:', hostname: '127.0.0.1', port: '8094', pathname: '/webui/' };
	const route = (target: number, published: number) =>
		composeServiceRoute({
			ConfiguredTargetPort: 3000,
			Publishers: [{ TargetPort: target, PublishedPort: published, Protocol: 'tcp' }]
		});
	const replica1 = route(3000, 49153);
	const replica2 = route(3000, 49154);
	assert.deepEqual(replica1, { publishedPort: 49153 });
	assert.deepEqual(replica2, { publishedPort: 49154 });
	assert.deepEqual(
		composeServiceLink({ serviceName: 'web', projectName: 'demo', ...replica1 }, directIp),
		{ url: 'http://127.0.0.1:49153/' }
	);
	assert.deepEqual(
		composeServiceLink(
			{ serviceName: 'web', projectName: 'demo', replica: '2', ...replica2 },
			directIp
		),
		{ url: 'http://127.0.0.1:49154/' }
	);

	// Changing the configured target port before recreating the container must not
	// silently open an unrelated runtime TCP port.
	const mismatched = route(9090, 49153);
	assert.equal(mismatched.publishedPort, undefined);
	assert.match(mismatched.portMismatchReason ?? '', /3000/);
	const mismatchedLink = composeServiceLink(
		{ serviceName: 'web', projectName: 'demo', ...mismatched },
		directIp
	);
	assert.equal(mismatchedLink.url, undefined);
	assert.match(mismatchedLink.unsupportedReason ?? '', /3000/);

	// Without configured ports (e.g. moved/missing config), use the runtime TCP publisher.
	assert.deepEqual(
		composeServiceRoute({
			Publishers: [{ TargetPort: 9090, PublishedPort: 49153, Protocol: 'tcp' }]
		}),
		{ publishedPort: 49153 }
	);
});
