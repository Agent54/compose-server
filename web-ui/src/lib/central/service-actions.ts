import type { ComposeProject, ComposeService } from './types';

export type ServiceWatchCoverage =
	| { kind: 'none' }
	| { kind: 'independent' }
	| { kind: 'project' }
	| { kind: 'group'; services: string[] };

export type WatchControlAction =
	| { kind: 'start'; label: string }
	| { kind: 'stop'; label: string }
	| { kind: 'blocked'; label: string };

type ActionAvailability = {
	kind: 'hidden' | 'disabled' | 'enabled';
	label: string;
};

function action(visible: boolean, label: string, blocked?: string): ActionAvailability {
	if (!visible) return { kind: 'hidden', label };
	return blocked ? { kind: 'disabled', label: blocked } : { kind: 'enabled', label };
}

export type ComposeActions = {
	primary: ActionAvailability & { operation: 'start' | 'stop' };
	start: ActionAvailability;
	stop: ActionAvailability;
	restart: ActionAvailability;
	pause: ActionAvailability;
	unpause: ActionAvailability;
	startWithoutRebuild: ActionAvailability;
	removeConfirmMessage: string;
	watch: WatchControlAction;
};

// A project name belongs to one directory and the server supplies its single
// canonical ordered config file list. The path recorded on a container goes
// stale when its folder is moved and is only used when the project has none.
export function composeActionPath(
	project: Pick<ComposeProject, 'path'>,
	service?: Pick<ComposeService, 'composePath'>
): string {
	return (project.path || service?.composePath || '').trim();
}

export function isProjectWatchActive(project: Pick<ComposeProject, 'watches'>): boolean {
	return project.watches.some((scope) => !scope.services?.length);
}

export function serviceWatchCoverage(
	project: Pick<ComposeProject, 'watches'>,
	serviceName: string
): ServiceWatchCoverage {
	for (const scope of project.watches) {
		if (!scope.services?.length) {
			return { kind: 'project' };
		}
		if (scope.services.includes(serviceName)) {
			if (scope.services.length === 1) {
				return { kind: 'independent' };
			}
			return { kind: 'group', services: scope.services };
		}
	}
	return { kind: 'none' };
}

export function isServiceWatched(
	project: Pick<ComposeProject, 'watches'>,
	serviceName: string
): boolean {
	return serviceWatchCoverage(project, serviceName).kind !== 'none';
}

export function isServiceIndependentlyWatched(
	project: Pick<ComposeProject, 'watches'>,
	serviceName: string
): boolean {
	return serviceWatchCoverage(project, serviceName).kind === 'independent';
}

function startWatchAction(project: Pick<ComposeProject, 'containersOnly'>, name: string): WatchControlAction {
	return project.containersOnly
		? { kind: 'blocked', label: 'Watching requires a matching Compose configuration' }
		: { kind: 'start', label: `Watch ${name}` };
}

export function serviceWatchAction(
	project: Pick<ComposeProject, 'name' | 'watches' | 'containersOnly'>,
	serviceName: string
): WatchControlAction {
	const coverage = serviceWatchCoverage(project, serviceName);
	switch (coverage.kind) {
		case 'none':
			return startWatchAction(project, serviceName);
		case 'independent':
			return { kind: 'stop', label: `Stop watching ${serviceName}` };
		case 'project':
			return {
				kind: 'blocked',
				label: `Watched via ${project.name} project watch — stop watching ${project.name} to disable`
			};
		case 'group':
			return {
				kind: 'blocked',
				label: `Watched together with ${coverage.services.join(', ')} — stop project watches to disable`
			};
	}
}

export function projectWatchAction(
	project: Pick<ComposeProject, 'name' | 'watches' | 'containersOnly'>
): WatchControlAction {
	if (isProjectWatchActive(project)) {
		return { kind: 'stop', label: `Stop watching ${project.name}` };
	}
	if (project.watches.length > 0) {
		return { kind: 'stop', label: `Stop all watches in ${project.name}` };
	}
	return startWatchAction(project, project.name);
}

function watchedMutationBlockReason(
	project: Pick<ComposeProject, 'name'>,
	serviceName: string,
	coverage: ServiceWatchCoverage,
	action: string
): string | undefined {
	switch (coverage.kind) {
		case 'none':
			return undefined;
		case 'independent':
			return `Stop watching ${serviceName} before ${action} it`;
		case 'project':
			return `Watched via ${project.name} project watch — stop watching ${project.name} before ${action} ${serviceName}`;
		case 'group':
			return `Watched together with ${coverage.services.join(', ')} — stop project watches before ${action} ${serviceName}`;
	}
}

function broaderWatchRebuildBlockReason(
	project: Pick<ComposeProject, 'name'>,
	coverage: ServiceWatchCoverage
): string | undefined {
	if (coverage.kind === 'project') {
		return `Watched via ${project.name} project watch — restart ${project.name} or stop watching ${project.name} first`;
	}
	if (coverage.kind === 'group') {
		return `Watched together with ${coverage.services.join(', ')} — stop project watches first`;
	}
	return undefined;
}

function stopServiceLabel(
	project: Pick<ComposeProject, 'name'>,
	serviceName: string,
	coverage: ServiceWatchCoverage
): string {
	switch (coverage.kind) {
		case 'none':
			return `Stop ${serviceName}`;
		case 'independent':
			return `Stop ${serviceName} (stops watch)`;
		case 'project':
			return `Stop ${serviceName} (also stops ${project.name} project watch)`;
		case 'group':
			return `Stop ${serviceName} (also stops ${coverage.services.join(', ')} watch)`;
	}
}

function removeServiceConfirmMessage(
	project: Pick<ComposeProject, 'name'>,
	serviceName: string,
	coverage: ServiceWatchCoverage
): string {
	const base = `Remove service ${serviceName} containers?`;
	switch (coverage.kind) {
		case 'none':
			return base;
		case 'independent':
			return `${base}\n\nThis will also stop watching ${serviceName}.`;
		case 'project':
			return `${base}\n\nThis will also stop the ${project.name} project watch.`;
		case 'group':
			return `${base}\n\nThis will also stop the ${coverage.services.join(', ')} watch.`;
	}
}

type ContainerState = ComposeService['state'];

export function normalizeProjectStatusState(value: string): ContainerState {
	switch (value.trim().toLowerCase()) {
		case 'running':
		case 'up':
			return 'running';
		case 'restarting':
			return 'restarting';
		case 'paused':
			return 'paused';
		case 'uncreated':
			return 'uncreated';
		case 'created':
			return 'created';
		case 'exited':
		case 'dead':
		case 'stopped':
		case 'stop':
			return 'exited';
		default:
			return 'unknown';
	}
}

// /ls returns a count for each container state. Keep the individual states
// for actions, even when the project row displays a single mixed status.
export function projectStates(project: Pick<ComposeProject, 'state' | 'statusLabel'>) {
	const states = new Set<ContainerState>();
	for (const match of project.statusLabel.matchAll(/([a-z-]+)(?:\((\d+)\))?/gi)) {
		if (Number(match[2] ?? 1) > 0) states.add(normalizeProjectStatusState(match[1]));
	}
	if (!states.size) states.add(normalizeProjectStatusState(project.state));
	return states;
}

function lifecycleActions(
	name: string,
	states: ReadonlySet<ContainerState>,
	stopLabel: string,
	blocks: { start?: string; rebuild?: string; pause?: string; unpause?: string }
) {
	const running = states.has('running');
	const paused = states.has('paused');
	const active = running || paused || states.has('restarting');
	const startable = states.has('created') || states.has('exited') || states.has('uncreated') || states.has('unknown');
	const start = action(startable, `Start ${name}`, blocks.start);
	const stop = action(active, stopLabel);
	const primary: ComposeActions['primary'] = active
		? { ...stop, operation: 'stop' }
		: { ...start, operation: 'start' };

	return {
		primary,
		start,
		stop,
		restart: action(running || paused, `Restart ${name}`, blocks.rebuild),
		pause: action(running, `Pause ${name}`, blocks.pause),
		unpause: action(paused, `Resume ${name}`, blocks.unpause),
		startWithoutRebuild: action(states.has('uncreated'), `Start ${name} without rebuilding`, blocks.rebuild)
	};
}

export function getServiceActions(
	project: Pick<ComposeProject, 'name' | 'watches' | 'containersOnly'>,
	service: Pick<ComposeService, 'serviceName' | 'state'>
): ComposeActions {
	const name = service.serviceName;
	const coverage = serviceWatchCoverage(project, name);
	const rebuild = project.containersOnly
		? watchedMutationBlockReason(project, name, coverage, 'restarting')
		: broaderWatchRebuildBlockReason(project, coverage);
	return {
		...lifecycleActions(name, new Set([service.state]), stopServiceLabel(project, name, coverage), {
			start: service.state === 'uncreated'
				? rebuild
				: watchedMutationBlockReason(project, name, coverage, 'starting'),
			rebuild,
			pause: watchedMutationBlockReason(project, name, coverage, 'pausing'),
			unpause: watchedMutationBlockReason(project, name, coverage, 'resuming')
		}),
		removeConfirmMessage: removeServiceConfirmMessage(project, name, coverage),
		watch: serviceWatchAction(project, name)
	};
}

export function getProjectActions(
	project: Pick<ComposeProject, 'name' | 'state' | 'statusLabel' | 'watches' | 'containersOnly'>
): ComposeActions {
	const { name } = project;
	const watching = project.watches.length > 0;
	const rebuild = watching && (project.containersOnly || !isProjectWatchActive(project))
		? `Active watches in ${name} — stop watches before modifying ${name}`
		: undefined;
	const stopLabel = watching ? `Stop ${name} (stops watches)` : `Stop ${name}`;
	return {
		...lifecycleActions(name, projectStates(project), stopLabel, {
			start: rebuild,
			rebuild,
			pause: watching ? `Stop watching ${name} before pausing it` : undefined,
			unpause: watching ? `Stop watching ${name} before resuming it` : undefined
		}),
		removeConfirmMessage: watching
			? `Remove project ${name} containers?\n\nThis will also stop all active watches in ${name}.`
			: `Remove project ${name} containers?`,
		watch: projectWatchAction(project)
	};
}
