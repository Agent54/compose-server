import type {
	ComposeBuild,
	ComposeProcessSnapshot,
	ComposeProject,
	ComposeService,
	ProjectResources,
	RuntimeStatus,
	UiState,
	WatchScope
} from './types';

type ListedProject = {
	ID?: string;
	Name?: string;
	group?: string;
	checkoutKind?: ComposeProject['checkoutKind'];
	containersOnly?: boolean;
	Status?: string;
	ConfigFiles?: string;
	Reason?: string;
	watching?: boolean;
	watchingServices?: string[];
	watches?: Array<{ services?: string[] }>;
	missingConfigFiles?: string[];
};

type ListedPortPublisher = {
	URL?: string;
	TargetPort?: number;
	PublishedPort?: number;
	Protocol?: string;
};

type ListedContainer = {
	ID?: string;
	Id?: string;
	id?: string;
	Name?: string;
	name?: string;
	Names?: string | string[];
	Service?: string;
	service?: string;
	Project?: string;
	project?: string;
	State?: string;
	state?: string;
	Status?: string;
	status?: string;
	Health?: string;
	health?: string;
	path?: string;
	composePath?: string;
	configFiles?: string;
	ConfigFiles?: string;
	Labels?: Record<string, string>;
	labels?: Record<string, string>;
	Publishers?: ListedPortPublisher[] | null;
	ConfiguredTargetPort?: number;
	AppProtocol?: string;
};

type RefreshResult = {
	projects: ComposeProject[];
	services: ComposeService[];
};

type UpResponse = {
	ok?: boolean;
	project?: string;
	configFiles?: string;
	buildId?: string;
	buildUrl?: string;
	watching?: boolean;
	watchUrl?: string;
};

type ListedBuild = {
	id?: string;
	project?: string;
	services?: string[];
	status?: string;
	startedAt?: string;
	finishedAt?: string | null;
	success?: boolean | null;
	streamUrl?: string;
};

type ListedProcessSnapshot = {
	ID?: string;
	Id?: string;
	id?: string;
	Name?: string;
	name?: string;
	Service?: string;
	service?: string;
	Replica?: string;
	replica?: string;
	Titles?: string[];
	titles?: string[];
	Processes?: string[][];
	processes?: string[][];
};

function normalizeVersion(version: string) {
	return version.replace(/^v/i, '') || '1';
}

function joinUrl(serverUrl: string, version: string, path: string) {
	const base = serverUrl.trim().replace(/\/+$/, '');
	return `${base}/v${normalizeVersion(version)}${path}`;
}

export function resolveBuildStreamUrl(
	ui: Pick<UiState, 'serverUrl' | 'apiVersion'>,
	streamUrl: string
) {
	const trimmed = streamUrl.trim();

	if (!trimmed) {
		return '';
	}

	if (/^https?:\/\//i.test(trimmed)) {
		return trimmed;
	}

	if (/^\/v[0-9.]+\//i.test(trimmed)) {
		return `${ui.serverUrl.trim().replace(/\/+$/, '')}${trimmed}`;
	}

	return joinUrl(ui.serverUrl, ui.apiVersion, trimmed);
}

export function allBuildsStreamUrl(ui: Pick<UiState, 'serverUrl' | 'apiVersion'>) {
	return joinUrl(ui.serverUrl, ui.apiVersion, '/builds/stream');
}

export function composeLogsStreamUrl(
	ui: Pick<UiState, 'serverUrl' | 'apiVersion'>,
	project: string,
	options?: {
		path?: string;
		services?: string[];
		follow?: boolean;
		tail?: string;
		since?: string;
		until?: string;
		timestamps?: boolean;
		index?: string;
	}
) {
	const params = new URLSearchParams();

	if (options?.path) {
		params.set('path', options.path);
	}

	for (const service of options?.services ?? []) {
		params.append('service', service);
	}

	if (typeof options?.follow === 'boolean') {
		params.set('follow', String(options.follow));
	}

	if (options?.tail) {
		params.set('tail', options.tail);
	}

	if (options?.since) {
		params.set('since', options.since);
	}

	if (options?.until) {
		params.set('until', options.until);
	}

	if (typeof options?.timestamps === 'boolean') {
		params.set('timestamps', String(options.timestamps));
	}

	if (options?.index) {
		params.set('index', options.index);
	}

	const query = params.toString();
	const path = `/logs/${encodeURIComponent(project)}`;

	return `${joinUrl(ui.serverUrl, ui.apiVersion, path)}${query ? `?${query}` : ''}`;
}

function summarizeErrorPayload(payload: unknown): string {
	if (typeof payload === 'string') {
		return payload.trim();
	}

	if (!payload || typeof payload !== 'object') {
		return '';
	}

	const objectPayload = payload as Record<string, unknown>;

	for (const key of ['message', 'error', 'detail', 'reason']) {
		const value = objectPayload[key];

		if (typeof value === 'string' && value.trim()) {
			return value.trim();
		}
	}

	return '';
}

async function responseError(action: string, response: Response): Promise<Error> {
	let detail = '';

	try {
		const text = (await response.text()).trim();

		if (text) {
			try {
				detail = summarizeErrorPayload(JSON.parse(text)) || text;
			} catch {
				detail = text;
			}
		}
	} catch {
		detail = '';
	}

	const statusSuffix = response.statusText ? ` ${response.statusText}` : '';
	const baseMessage = `${action} failed (${response.status}${statusSuffix})`;

	return new Error(detail ? `${baseMessage}: ${detail}` : baseMessage);
}

// Bound snapshot reads, including their bodies. Builds, actions and live
// streams have different lifetimes and must not use this deadline.
async function readSnapshot<T>(
	url: string,
	action: string,
	read: (response: Response) => Promise<T>,
	accept = 'application/json'
): Promise<T> {
	const controller = new AbortController();
	const timeout = setTimeout(() => controller.abort(), 5000);
	try {
		const response = await fetch(url, { headers: { accept }, signal: controller.signal });
		if (!response.ok) throw await responseError(action, response);
		return await read(response);
	} catch (error) {
		if (controller.signal.aborted) {
			throw new Error(
				`${action} timed out after 5 seconds. The container VM may be busy; try again shortly.`
			);
		}
		throw error;
	} finally {
		clearTimeout(timeout);
	}
}

function normalizeListedState(rawState: string, rawStatus: string) {
	const state = rawState.trim().toLowerCase();
	const status = rawStatus.trim().toLowerCase();

	if (state === 'restarting' || status.startsWith('restarting')) {
		return 'restarting' as const;
	}

	if (state === 'paused' || status.includes('paused')) {
		return 'paused' as const;
	}

	if (state === 'running' || status === 'up' || status.startsWith('up ')) {
		return 'running' as const;
	}

	if (state === 'exited' || state === 'dead' || status.startsWith('exited')) {
		return 'exited' as const;
	}

	if (
		state === 'stopped' ||
		state === 'stop' ||
		status === 'stopped' ||
		status.startsWith('stopped')
	) {
		return 'stopped' as const;
	}

	if (state === 'created') {
		return 'created' as const;
	}

	if (state === 'uncreated' || status === 'uncreated') {
		return 'uncreated' as const;
	}

	return 'unknown' as const;
}

function toProject(raw: ListedProject): ComposeProject {
	const name = String(raw.Name ?? raw.ID ?? '').trim();
	const id = String(raw.ID ?? name).trim();
	const rawStatus = String(raw.Status ?? '').trim();
	const statusMatch = /^([a-z-]+)(?:\((\d+)\))?$/i.exec(rawStatus);
	const statusName = statusMatch?.[1] ?? '';
	const containerCount = Number(statusMatch?.[2] ?? 0);
	const normalizedState = normalizeListedState(statusName, rawStatus);
	const configError = String(raw.Reason ?? '').trim();
	const watchingServices = Array.isArray(raw.watchingServices)
		? raw.watchingServices.map((service) => String(service).trim()).filter(Boolean)
		: [];
	const watches: WatchScope[] = Array.isArray(raw.watches)
		? raw.watches.map((scope) => ({
				...(Array.isArray(scope?.services) && scope.services.length
					? {
							services: scope.services
								.map((service) => String(service).trim())
								.filter(Boolean)
						}
					: {})
			}))
		: [];
	const watching = watches.length > 0;

	return {
		id,
		name,
		group: raw.group,
		checkoutKind: raw.checkoutKind,
		containersOnly: raw.containersOnly === true,
		path: String(raw.ConfigFiles ?? '').trim(),
		state:
			normalizedState === 'running' ||
			normalizedState === 'restarting' ||
			normalizedState === 'paused' ||
			normalizedState === 'exited' ||
			normalizedState === 'uncreated' ||
			normalizedState === 'stopped'
				? normalizedState
				: 'stopped',
		statusLabel: rawStatus || 'unknown',
		// Always set so a fixed project clears the error held in the collection.
		configError: configError || undefined,
		containerCount,
		watching,
		watchingServices,
		watches,
		expanded: false,
		updatedLabel: 'just now'
	};
}

function parseProjects(payload: unknown) {
	if (Array.isArray(payload)) {
		return payload as ListedProject[];
	}

	if (payload && typeof payload === 'object') {
		const objectPayload = payload as { projects?: unknown; items?: unknown };

		if (Array.isArray(objectPayload.projects)) {
			return objectPayload.projects as ListedProject[];
		}

		if (Array.isArray(objectPayload.items)) {
			return objectPayload.items as ListedProject[];
		}
	}

	return [];
}

function firstNonEmptyString(...values: unknown[]) {
	for (const value of values) {
		const normalized = String(value ?? '').trim();

		if (normalized) {
			return normalized;
		}
	}

	return '';
}

function parseServiceState(rawState: string, rawStatus: string): ComposeService['state'] {
	const normalized = normalizeListedState(rawState, rawStatus);
	return normalized === 'stopped' ? 'exited' : normalized;
}

function parseHealth(raw: ListedContainer): ComposeService['health'] {
	const health = String(raw.Health ?? raw.health ?? '')
		.trim()
		.toLowerCase();

	if (health === 'healthy' || health === 'unhealthy') {
		return health;
	}

	const status = String(raw.Status ?? raw.status ?? '').toLowerCase();

	if (status.includes('healthy')) {
		return 'healthy';
	}

	if (status.includes('unhealthy')) {
		return 'unhealthy';
	}

	return undefined;
}

function stripHealthSuffix(statusText: string) {
	return statusText.replace(/\s*\((healthy|unhealthy)\)\s*$/i, '').trim();
}

function parseContainerName(raw: ListedContainer, fallback: string) {
	const names = raw.Names;

	if (Array.isArray(names) && names.length) {
		return names[0]?.replace(/^\//, '') || fallback;
	}

	if (typeof names === 'string' && names.trim()) {
		return names.replace(/^\//, '');
	}

	return fallback;
}

function parseComposePath(raw: ListedContainer) {
	const directPath = firstNonEmptyString(
		raw.composePath,
		raw.configFiles,
		raw.ConfigFiles,
		raw.path
	);

	if (directPath) {
		return directPath;
	}

	const labels = raw.Labels ?? raw.labels;

	if (!labels || typeof labels !== 'object') {
		return undefined;
	}

	const composePath = labels['com.docker.compose.project.config_files']?.trim();
	return composePath || undefined;
}

function parseReplica(raw: ListedContainer) {
	const labels = raw.Labels ?? raw.labels;
	const replica = labels?.['com.docker.compose.container-number']?.trim();
	return replica || undefined;
}

export type ServiceLinkLocation = {
	protocol?: string;
	hostname?: string;
	port?: string;
	pathname?: string;
};

export type ServiceLink = {
	url?: string;
	unsupportedReason?: string;
};

function isLocalhostHostname(hostname: string) {
	return hostname === 'localhost' || hostname.endsWith('.localhost');
}

function formatHostForUrl(hostname: string) {
	return hostname.includes(':') && !hostname.startsWith('[') ? `[${hostname}]` : hostname;
}

export function composeServiceLink(
	service: Pick<ComposeService, 'serviceName' | 'projectName'> &
		Partial<Pick<ComposeService, 'replica' | 'appProtocol' | 'publishedPort' | 'portMismatchReason'>>,
	location?: ServiceLinkLocation
): ServiceLink {
	const serviceName = service.serviceName.trim().toLowerCase();
	const projectName = service.projectName.trim().toLowerCase();
	const replica = Number(service.replica);
	const replicaSuffix = Number.isInteger(replica) && replica > 1 ? `_${replica}` : '';
	const name = `${serviceName}_${projectName}${replicaSuffix}`;
	const appProtocol = service.appProtocol?.trim().toLowerCase() ?? '';
	const isHttpProtocol = appProtocol === '' || appProtocol === 'http';

	const loc = location ?? (typeof window === 'undefined' ? undefined : window.location);
	if (!loc) {
		if (!isHttpProtocol) {
			return {
				unsupportedReason: `Protocol ${appProtocol} is not supported by the HTTP app gateway`
			};
		}
		return { url: `//${name}.localhost/` };
	}

	const protocol = (loc.protocol ?? '').toLowerCase();
	const hostname = (loc.hostname ?? '').toLowerCase();
	const port = loc.port ?? '';
	const pathname = loc.pathname ?? '';

	// Served directly from compose serve (direct IP/non-localhost host, or /webui
	// outside the *.app.localhost HTTPS gateway): link to the published host port
	// regardless of whether the direct UI itself is served over HTTP or HTTPS.
	const isHttpsAppGatewayHost = protocol === 'https:' && hostname.endsWith('.app.localhost');
	const isDirectServer =
		(hostname !== '' && !isLocalhostHostname(hostname)) ||
		(!isHttpsAppGatewayHost && (pathname === '/webui' || pathname.startsWith('/webui/')));
	if (isDirectServer) {
		if (
			typeof service.publishedPort === 'number' &&
			Number.isInteger(service.publishedPort) &&
			service.publishedPort > 0 &&
			service.publishedPort < 65536
		) {
			if (!isHttpProtocol && appProtocol !== 'https') {
				return {
					unsupportedReason: `Protocol ${appProtocol} cannot be opened in a browser`
				};
			}
			const scheme = appProtocol === 'https' ? 'https' : 'http';
			const directHost = formatHostForUrl(hostname || 'localhost');
			return { url: `${scheme}://${directHost}:${service.publishedPort}/` };
		}
		return {
			unsupportedReason: service.portMismatchReason ?? 'No published host port for direct access'
		};
	}

	// Behind the HTTPS front door (*.localhost / localhost): HTTP services use the
	// signed *.app.localhost alias; native TLS passthrough is not supported.
	if (protocol === 'https:') {
		if (!isHttpProtocol) {
			return {
				unsupportedReason: `Protocol ${appProtocol} is not supported by the HTTP app gateway`
			};
		}
		return { url: `https://${name}.app.localhost${port ? `:${port}` : ''}/` };
	}

	// Served through the HTTP localhost router: HTTP services route via *.localhost.
	if (!isHttpProtocol) {
		return {
			unsupportedReason: `Protocol ${appProtocol} is not supported by the HTTP app gateway`
		};
	}
	return { url: `http://${name}.localhost${port ? `:${port}` : ''}/` };
}

export function composeServiceUrl(
	service: Pick<ComposeService, 'serviceName' | 'projectName'> &
		Partial<Pick<ComposeService, 'replica' | 'appProtocol' | 'publishedPort' | 'portMismatchReason'>>,
	location?: ServiceLinkLocation
) {
	return composeServiceLink(service, location).url ?? '';
}

function validPortNumber(value: unknown): number | undefined {
	const parsed = Number(value);
	return Number.isInteger(parsed) && parsed > 0 && parsed < 65536 ? parsed : undefined;
}

export function composeServiceRoute(
	raw: Pick<ListedContainer, 'ConfiguredTargetPort' | 'AppProtocol' | 'Publishers'>
): Partial<Pick<ComposeService, 'appProtocol' | 'publishedPort' | 'portMismatchReason'>> {
	const target = raw.ConfiguredTargetPort;
	const protocol = raw.AppProtocol ? { appProtocol: raw.AppProtocol } : {};
	const binding = raw.Publishers?.find(
		(pub) =>
			(pub.Protocol ?? 'tcp') === 'tcp' &&
			(target === undefined || pub.TargetPort === target) &&
			validPortNumber(pub.PublishedPort) !== undefined
	);
	const publishedPort = validPortNumber(binding?.PublishedPort);
	if (publishedPort !== undefined) return { ...protocol, publishedPort };
	if (target === undefined) return protocol;
	return {
		...protocol,
		portMismatchReason: `Running container does not publish configured target port ${target}; recreate the service to apply port changes`
	};
}

function toService(
	raw: ListedContainer,
	project: Pick<ComposeProject, 'id' | 'path'>,
	index: number
): ComposeService {
	const serviceName = firstNonEmptyString(
		raw.Service,
		raw.service,
		raw.Name,
		raw.name,
		`service-${index + 1}`
	);
	const containerName = parseContainerName(
		raw,
		firstNonEmptyString(raw.Name, raw.name, serviceName)
	);
	const containerId = firstNonEmptyString(
		raw.ID,
		raw.Id,
		raw.id,
		containerName,
		`${project.id}-${serviceName}-${index + 1}`
	);
	const rawState = String(raw.State ?? raw.state ?? '').trim();
	const rawStatus = String(raw.Status ?? raw.status ?? rawState).trim();

	return {
		id: `${project.id}:${containerId}`,
		containerId,
		projectId: project.id,
		projectName: firstNonEmptyString(raw.Project, raw.project, project.id),
		name: serviceName,
		serviceName,
		containerName,
		replica: parseReplica(raw),
		composePath: parseComposePath(raw),
		...composeServiceRoute(raw),
		state: parseServiceState(rawState, rawStatus),
		stateText: stripHealthSuffix(rawStatus || rawState || 'unknown'),
		health: parseHealth(raw)
	};
}

function parseServices(payload: unknown) {
	if (Array.isArray(payload)) {
		return payload as ListedContainer[];
	}

	if (payload && typeof payload === 'object') {
		const objectPayload = payload as { containers?: unknown; services?: unknown; items?: unknown };

		if (Array.isArray(objectPayload.containers)) {
			return objectPayload.containers as ListedContainer[];
		}

		if (Array.isArray(objectPayload.services)) {
			return objectPayload.services as ListedContainer[];
		}

		if (Array.isArray(objectPayload.items)) {
			return objectPayload.items as ListedContainer[];
		}
	}

	return [];
}

function parseProcessSnapshots(payload: unknown) {
	if (Array.isArray(payload)) {
		return payload as ListedProcessSnapshot[];
	}

	if (payload && typeof payload === 'object') {
		const objectPayload = payload as { containers?: unknown; items?: unknown; processes?: unknown };

		if (Array.isArray(objectPayload.containers)) {
			return objectPayload.containers as ListedProcessSnapshot[];
		}

		if (Array.isArray(objectPayload.items)) {
			return objectPayload.items as ListedProcessSnapshot[];
		}

		if (Array.isArray(objectPayload.processes)) {
			return objectPayload.processes as ListedProcessSnapshot[];
		}
	}

	return [];
}

function parseBuilds(payload: unknown) {
	if (Array.isArray(payload)) {
		return payload as ListedBuild[];
	}

	if (payload && typeof payload === 'object') {
		const objectPayload = payload as { builds?: unknown; items?: unknown };

		if (Array.isArray(objectPayload.builds)) {
			return objectPayload.builds as ListedBuild[];
		}

		if (Array.isArray(objectPayload.items)) {
			return objectPayload.items as ListedBuild[];
		}
	}

	return [];
}

function toBuild(raw: ListedBuild, index: number): ComposeBuild {
	const id = String(raw.id ?? index + 1).trim();
	const projectName = String(raw.project ?? '').trim() || `project-${index + 1}`;
	const serviceNames = raw.services?.map((name) => name.trim()).filter(Boolean);

	return {
		id,
		projectId: projectName,
		projectName,
		kind: 'build',
		...(serviceNames?.length
			? {
					serviceNames,
					serviceName: serviceNames.length === 1 ? serviceNames[0] : undefined,
					targetName: serviceNames.join(', ')
				}
			: {}),
		status:
			raw.success === false
				? 'failed'
				: raw.success === true
					? 'succeeded'
					: raw.status === 'succeeded' || raw.status === 'failed' || raw.status === 'running'
						? raw.status
						: 'running',
		startedAt: String(raw.startedAt ?? ''),
		serverStartedAt: String(raw.startedAt ?? ''),
		finishedAt: raw.finishedAt ?? null,
		success: typeof raw.success === 'boolean' ? raw.success : null,
		streamUrl: String(raw.streamUrl ?? '').trim() || `/builds/${encodeURIComponent(id)}/stream`
	};
}

function toProcessSnapshot(
	raw: ListedProcessSnapshot,
	project: Pick<ComposeProject, 'id'>
): ComposeProcessSnapshot {
	const containerId = String(raw.ID ?? raw.Id ?? raw.id ?? crypto.randomUUID());
	const containerName = String(raw.Name ?? raw.name ?? '');

	return {
		id: `${project.id}:${containerId}`,
		projectId: project.id,
		containerId,
		containerName,
		serviceName: String(raw.Service ?? raw.service ?? containerName),
		replica: raw.Replica ?? raw.replica,
		titles: Array.isArray(raw.Titles ?? raw.titles) ? [...(raw.Titles ?? raw.titles ?? [])] : [],
		processes: Array.isArray(raw.Processes ?? raw.processes)
			? [...(raw.Processes ?? raw.processes ?? [])]
			: []
	};
}

export async function refreshProjectsFromServer(ui: UiState): Promise<RefreshResult> {
	// Search locally so path and group matches survive a background refresh.
	const payload = await readSnapshot(
		`${joinUrl(ui.serverUrl, ui.apiVersion, '/ls')}?all=true`,
		'Listing projects',
		(response) => response.json() as Promise<unknown>
	);
	const projects = parseProjects(payload).map(toProject);

	return {
		projects,
		services: []
	};
}

export async function checkHealth(ui: UiState) {
	await readSnapshot(
		joinUrl(ui.serverUrl, ui.apiVersion, '/_ping'),
		'Checking /_ping',
		async (response) => {
			await response.body?.cancel();
		}
	);
}

export async function startProject(
	ui: UiState,
	request: {
		project: string;
		path: string;
		watch: boolean;
		services?: string[];
		build?: boolean;
		removeOrphans?: boolean;
		async?: boolean;
	}
) {
	const response = await fetch(joinUrl(ui.serverUrl, ui.apiVersion, '/up'), {
		method: 'POST',
		headers: {
			'content-type': 'application/json'
		},
		body: JSON.stringify({ build: true, removeOrphans: true, ...request })
	});

	if (!response.ok) {
		throw await responseError('Starting project via /up', response);
	}

	const payload = ((await response.json()) as UpResponse | null) ?? {};

	return {
		accepted: response.status === 202,
		buildId: payload.buildId?.trim() || undefined,
		buildUrl: payload.buildUrl?.trim() || undefined,
		watching: payload.watching,
		watchUrl: payload.watchUrl?.trim() || undefined
	};
}

async function postProjectAction(
	ui: UiState,
	path: string,
	endpoint: string,
	projectId: string,
	body: Record<string, unknown>
) {
	const response = await fetch(joinUrl(ui.serverUrl, ui.apiVersion, `/${endpoint}/${projectId}`), {
		method: 'POST',
		headers: {
			'content-type': 'application/json'
		},
		body: JSON.stringify({ path, ...body })
	});

	if (!response.ok) {
		throw await responseError(`Running /${endpoint} for ${projectId}`, response);
	}
}

export async function startServices(
	ui: UiState,
	project: Pick<ComposeProject, 'id' | 'path'>,
	services?: string[]
) {
	await postProjectAction(ui, project.path, 'start', project.id, {
		...(services?.length ? { services } : {}),
		wait: false
	});
}

export async function restartServices(
	ui: UiState,
	project: Pick<ComposeProject, 'id' | 'path'>,
	services?: string[]
) {
	await postProjectAction(ui, project.path, 'restart', project.id, {
		...(services?.length ? { services } : {})
	});
}

export async function startContainer(
	ui: UiState,
	project: Pick<ComposeProject, 'id' | 'path'>,
	containerId: string
) {
	const response = await fetch(
		joinUrl(ui.serverUrl, ui.apiVersion, `/start/${encodeURIComponent(project.id)}/container`),
		{
			method: 'POST',
			headers: {
				'content-type': 'application/json'
			},
			body: JSON.stringify({ path: project.path, container: containerId })
		}
	);

	if (!response.ok) {
		throw await responseError(`Starting container ${containerId}`, response);
	}
}

export async function stopServices(
	ui: UiState,
	project: Pick<ComposeProject, 'id' | 'path'>,
	services?: string[]
) {
	await postProjectAction(ui, project.path, 'stop', project.id, {
		...(services?.length ? { services } : {})
	});
}

export async function stopProjectWatch(
	ui: UiState,
	project: Pick<ComposeProject, 'id'>,
	services?: string[]
) {
	const params = new URLSearchParams();
	for (const service of services ?? []) {
		params.append('service', service);
	}
	const query = params.toString();
	const response = await fetch(
		`${joinUrl(ui.serverUrl, ui.apiVersion, `/watch/${encodeURIComponent(project.id)}`)}${query ? `?${query}` : ''}`,
		{ method: 'DELETE' }
	);

	// An absent watch is already stopped, including when the UI's snapshot is stale.
	if (!response.ok && response.status !== 404) {
		throw await responseError(`Stopping watch for ${project.id}`, response);
	}
}

export async function removeServices(
	ui: UiState,
	project: Pick<ComposeProject, 'id' | 'path'>,
	services?: string[]
) {
	await postProjectAction(ui, project.path, 'rm', project.id, {
		force: true,
		stop: true,
		...(services?.length ? { services } : {})
	});
}

export async function pauseServices(
	ui: UiState,
	project: Pick<ComposeProject, 'id' | 'path'>,
	services?: string[]
) {
	await postProjectAction(ui, project.path, 'pause', project.id, {
		...(services?.length ? { services } : {})
	});
}

export async function unpauseServices(
	ui: UiState,
	project: Pick<ComposeProject, 'id' | 'path'>,
	services?: string[]
) {
	await postProjectAction(ui, project.path, 'unpause', project.id, {
		...(services?.length ? { services } : {})
	});
}

export async function loadProjectServices(
	ui: UiState,
	project: Pick<ComposeProject, 'id' | 'path' | 'containersOnly'>
): Promise<ComposeService[]> {
	const params = new URLSearchParams();
	params.set('all', 'true');
	if (project.containersOnly) params.set('containersOnly', 'true');
	else params.set('path', project.path);
	const payload = await readSnapshot(
		`${joinUrl(ui.serverUrl, ui.apiVersion, `/ps/${project.id}`)}?${params.toString()}`,
		`Loading /ps for ${project.id}`,
		(response) => response.json() as Promise<unknown>
	);
	return [
		...new Map(
			parseServices(payload)
				.map((service, index) => toService(service, project, index))
				.map((service) => [service.id, service] as const)
		).values()
	];
}

// Only a successful /ps can establish that a project has no containers.
export async function loadServiceSnapshots(
	ui: UiState,
	projects: Pick<ComposeProject, 'id' | 'path' | 'containersOnly'>[]
) {
	return Promise.all(
		projects.map(async (project) => {
			const source = { projectId: project.id, path: project.path, containersOnly: project.containersOnly };
			try {
				const services = await loadProjectServices(ui, project);
				return { ...source, services, error: undefined };
			} catch (error) {
				return {
					...source,
					services: undefined,
					error: error instanceof Error ? error.message : String(error)
				};
			}
		})
	);
}

export async function loadBuilds(ui: UiState): Promise<ComposeBuild[]> {
	const payload = await readSnapshot(
		joinUrl(ui.serverUrl, ui.apiVersion, '/builds'),
		'Loading /builds',
		(response) => response.json() as Promise<unknown>
	);
	return parseBuilds(payload).map(toBuild);
}

export async function loadSystemInfo(ui: UiState): Promise<Record<string, unknown>> {
	return await readSnapshot(
		joinUrl(ui.serverUrl, ui.apiVersion, '/system'),
		'Loading /system',
		async (response) => ((await response.json()) as Record<string, unknown> | null) ?? {}
	);
}

export async function loadRuntimeStatus(ui: UiState): Promise<RuntimeStatus> {
	return await readSnapshot(
		joinUrl(ui.serverUrl, ui.apiVersion, '/runtime-status'),
		'Loading /runtime-status',
		(response) => response.json() as Promise<RuntimeStatus>
	);
}

export async function loadProjectResources(
	ui: UiState,
	project: Pick<ComposeProject, 'name' | 'id' | 'path'>,
	options?: {
		path?: string;
		services?: string[];
		all?: boolean;
		granularity?: 'all' | 'container' | 'service' | 'project';
	}
): Promise<ProjectResources> {
	const params = new URLSearchParams();

	if (options?.path) {
		params.set('path', options.path);
	}

	for (const service of options?.services ?? []) {
		params.append('service', service);
	}

	if (typeof options?.all === 'boolean') {
		params.set('all', String(options.all));
	}

	if (options?.granularity) {
		params.set('granularity', options.granularity);
	}

	const query = params.toString();
	const projectName = project.name || project.id;
	return await readSnapshot(
		`${joinUrl(ui.serverUrl, ui.apiVersion, `/resources/${encodeURIComponent(projectName)}`)}${query ? `?${query}` : ''}`,
		`Loading /resources for ${projectName}`,
		async (response) =>
			((await response.json()) as ProjectResources | null) ?? {
				project: projectName,
				granularity: options?.granularity ?? 'all'
			}
	);
}

export async function executeProjectCommand(
	ui: UiState,
	project: Pick<ComposeProject, 'name' | 'id'>,
	body: {
		path?: string;
		container?: string;
		service?: string;
		index?: number;
		command?: string[];
		shell?: string;
		shellExecutable?: string;
		workingDir?: string;
		user?: string;
		env?: string[];
		privileged?: boolean;
		tty?: boolean;
		startStopped?: boolean;
	}
) {
	const projectName = project.name || project.id;
	const response = await fetch(
		joinUrl(ui.serverUrl, ui.apiVersion, `/exec/${encodeURIComponent(projectName)}`),
		{
			method: 'POST',
			headers: {
				'content-type': 'application/json'
			},
			body: JSON.stringify(body)
		}
	);

	if (!response.ok) {
		throw await responseError(`Starting /exec for ${projectName}`, response);
	}

	return ((await response.json()) as Record<string, unknown> | null) ?? {};
}

export async function killProjectProcess(
	ui: UiState,
	project: Pick<ComposeProject, 'name' | 'id'>,
	body: {
		path?: string;
		container?: string;
		service?: string;
		index?: number;
		pid: number;
		signal?: string;
		hard?: boolean;
	}
) {
	const projectName = project.name || project.id;
	const response = await fetch(
		joinUrl(ui.serverUrl, ui.apiVersion, `/top/${encodeURIComponent(projectName)}/kill`),
		{
			method: 'POST',
			headers: {
				'content-type': 'application/json'
			},
			body: JSON.stringify(body)
		}
	);

	if (!response.ok) {
		throw await responseError(`Killing process for ${projectName}`, response);
	}

	return ((await response.json()) as Record<string, unknown> | null) ?? {};
}

export async function loadProjectConfig(
	ui: UiState,
	projectId: string,
	path: string,
	format: 'yaml' | 'json' = 'yaml'
) {
	const params = new URLSearchParams();
	params.set('path', path);
	params.set('format', format);

	return await readSnapshot(
		`${joinUrl(ui.serverUrl, ui.apiVersion, `/config/${projectId}`)}?${params.toString()}`,
		`Loading /config for ${projectId}`,
		(response) => response.text(),
		format === 'json' ? 'application/json' : 'application/yaml, text/yaml, text/plain'
	);
}

export async function loadProjectProcesses(
	ui: UiState,
	project: Pick<ComposeProject, 'id'>
): Promise<ComposeProcessSnapshot[]> {
	const params = new URLSearchParams();
	params.set('all', 'true');

	const payload = await readSnapshot(
		`${joinUrl(ui.serverUrl, ui.apiVersion, `/top/${project.id}`)}?${params.toString()}`,
		`Loading /top for ${project.id}`,
		(response) => response.json() as Promise<unknown>
	);
	return parseProcessSnapshots(payload).map((entry) => toProcessSnapshot(entry, project));
}
