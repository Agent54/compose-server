<script lang="ts">
	import { eq } from '@tanstack/db';
	import { useLiveQuery } from '@tanstack/svelte-db';

	import { latestBuildFailure } from '$lib/central/build-state';
	import { hasActiveAction, type ServiceAction } from '$lib/central/action-state';
	import type { ComposeBuild } from '$lib/central/types';
	import Icon from '$lib/components/Icon.svelte';
	import ShellLink from '$lib/components/ShellLink.svelte';
	import { containerShellTarget, shellActionLabel, type ShellConfig } from '$lib/shell/launch';
	import { getServiceActions, isServiceWatched } from '$lib/central/service-actions';
	import {
		composeServiceLink,
		isExpectedServiceStop,
		servicePendingStatus,
		serviceStateRank,
		servicesCollection,
		type ComposeProject,
		type ComposeService
	} from '$lib/central';

	let {
		project,
		shellConfig,
		selectedContainerId,
		activeActions,
		builds,
		sortBy,
		refreshEpoch,
		onContainerSelect,
		onStartStop,
		onRestart,
		onOpenContextMenu,
		onUnpause,
		onWatchingToggle
	}: {
		project: ComposeProject;
		shellConfig: ShellConfig | null | undefined;
		selectedContainerId: string;
		activeActions: ServiceAction[];
		builds: ComposeBuild[];
		sortBy: 'path' | 'name' | 'status';
		refreshEpoch: number;
		onContainerSelect: (projectId: string, serviceId: string) => void;
		onStartStop: (project: ComposeProject, service: ComposeService) => void;
		onRestart: (project: ComposeProject, service: ComposeService) => void;
		onOpenContextMenu: (
			event: MouseEvent,
			project: ComposeProject,
			service: ComposeService
		) => void;
		onUnpause: (project: ComposeProject, service: ComposeService) => void;
		onWatchingToggle: (project: ComposeProject, service?: ComposeService) => void;
	} = $props();

	const servicesQuery = useLiveQuery(
		(q) =>
			q
				.from({ services: servicesCollection })
				.where(({ services }) => eq(services.projectId, project.id)),
		[() => project.id, () => refreshEpoch]
	);

	const services = $derived.by(() => {
		const entries = [...((servicesQuery.data ?? []) as ComposeService[])];

		return entries.sort((left, right) => {
			if (sortBy === 'status') {
				return (
					serviceStateRank(left.state, servicePendingStatusLabel(left)) -
						serviceStateRank(right.state, servicePendingStatusLabel(right)) ||
					left.serviceName.localeCompare(right.serviceName) ||
					left.containerName.localeCompare(right.containerName)
				);
			}

			return (
				left.serviceName.localeCompare(right.serviceName) ||
				left.containerName.localeCompare(right.containerName)
			);
		});
	});

	function serviceStateTone(service: ComposeService) {
		if (startButtonSpinning(service)) return 'service-state-pending';
		if (latestBuildFailure(builds, project, service)) return 'service-state-exited';
		if (service.state === 'running') {
			return 'service-state-running';
		}

		if (service.state === 'paused') {
			return 'service-state-paused';
		}

		if (service.state === 'uncreated') {
			return 'service-state-uncreated';
		}

		if (isExpectedServiceStop(service)) {
			return 'service-state-uncreated';
		}

		if (service.state === 'created') {
			return 'service-state-created';
		}

		if (service.state === 'unknown') {
			return 'service-state-unknown';
		}

		return 'service-state-exited';
	}

	function serviceStateIcon(service: ComposeService) {
		if (latestBuildFailure(builds, project, service)) return 'warning';
		if (service.state === 'uncreated') {
			return 'dotted-circle';
		}

		if (service.state === 'paused') {
			return 'pause';
		}

		if (service.state === 'running') {
			return 'play';
		}

		if (service.state === 'created') {
			return 'container';
		}

		if (service.state === 'unknown') {
			return 'pulse';
		}

		return 'stop';
	}

	function shouldShowServiceStatus(service: ComposeService) {
		return (
			Boolean(servicePendingStatusLabel(service) || latestBuildFailure(builds, project, service)) ||
			service.state !== 'uncreated'
		);
	}

	function startButtonSpinning(service: ComposeService) {
		return Boolean(servicePendingStatusLabel(service));
	}

	function servicePendingStatusLabel(service: ComposeService) {
		return servicePendingStatus(service, builds, activeActions);
	}

	function actionPending(service: ComposeService) {
		return hasActiveAction(activeActions, { projectId: project.id, serviceId: service.id });
	}

	function actionActive(kind: ServiceAction['kind'], service: ComposeService) {
		return hasActiveAction(activeActions, { projectId: project.id, serviceId: service.id }, kind);
	}

	function serviceDisplayStatusLabel(service: ComposeService) {
		return (
			servicePendingStatusLabel(service) ||
			(latestBuildFailure(builds, project, service) ? 'Build failed' : service.stateText)
		);
	}

	function serviceRowTooltipText(service: ComposeService) {
		const pendingStatus =
			servicePendingStatusLabel(service) ||
			(latestBuildFailure(builds, project, service) ? 'Build failed — see build output' : '');

		if (pendingStatus) {
			return `${service.containerName}\n${pendingStatus}`;
		}

		return service.health
			? `${service.containerName}\n${service.stateText} (${service.health})`
			: `${service.containerName}\n${service.stateText}`;
	}

	function isPrimaryMouse(event: MouseEvent) {
		return event.button === 0 && !event.ctrlKey;
	}
</script>

<div class="service-list">
	{#if services.length}
		{#each services as service (service.id)}
			{@const actions = getServiceActions(project, service)}
			{@const watchAction = actions.watch}
			<div class:selected={selectedContainerId === service.id} class="service-row">
				<button
					class="service-button row-tooltip-trigger"
					type="button"
					aria-label={`Select ${service.serviceName}`}
					oncontextmenu={(event) => onOpenContextMenu(event, project, service)}
					onclick={(event) => {
						if (!isPrimaryMouse(event)) return;
						onContainerSelect(project.id, service.id);
					}}
				>
					<span class={`service-state ${serviceStateTone(service)}`}>
						<Icon
							name={startButtonSpinning(service) ? 'refresh' : serviceStateIcon(service)}
							size={13}
							spinning={startButtonSpinning(service)}
						/>
					</span>
					<div class="service-copy">
						<span class="service-title">
							<span class="service-title-text">{service.serviceName}</span>
						</span>
						{#if shouldShowServiceStatus(service)}
							<span class="service-status">
								{serviceDisplayStatusLabel(service)}
								{#if service.health && !servicePendingStatusLabel(service)}
									<span class="health-tag">({service.health})</span>
								{/if}
							</span>
						{/if}
					</div>
					<span class="service-meta">
						{#if isServiceWatched(project, service.serviceName)}
							<span class="service-watch-indicator" aria-label="Watching">
								<Icon name="eye" size={12} />
							</span>
						{/if}
					</span>
				</button>
				<span class="row-tooltip-bubble" aria-hidden="true">{serviceRowTooltipText(service)}</span>

				<div class="row-actions">
					<ShellLink
						config={shellConfig}
						target={containerShellTarget(project, service)}
						label={`${shellActionLabel(service.state)} for ${service.serviceName}`}
						compact
					/>
					{#if service.state === 'running'}
						{@const serviceLink = composeServiceLink(service)}
						{#if serviceLink.url}
							<span class="tooltip-anchor" data-tooltip={`Open ${serviceLink.url}`}>
								<a
									class="overlay-button service-link"
									href={serviceLink.url}
									target="_blank"
									rel="external noreferrer"
									aria-label={`Open ${service.serviceName} in browser`}
								>
									<Icon name="link" size={13} />
								</a>
							</span>
						{:else if serviceLink.unsupportedReason}
							<span class="tooltip-anchor" data-tooltip={serviceLink.unsupportedReason}>
								<button
									class="overlay-button service-link"
									type="button"
									disabled
									aria-label={serviceLink.unsupportedReason}
								>
									<Icon name="link" size={13} />
								</button>
							</span>
						{/if}
					{/if}

					<span
						class="tooltip-anchor"
						data-tooltip={actions.primary.label}
					>
						<button
							class="overlay-button"
							type="button"
							aria-label={actions.primary.label}
							onmousedown={(event) => {
								if (!isPrimaryMouse(event)) return;
								onStartStop(project, service);
							}}
							disabled={actions.primary.kind !== 'enabled' ||
								(actions.primary.operation === 'stop'
									? actionPending(service)
									: Boolean(servicePendingStatusLabel(service)))}
						>
							<Icon
								name={actionActive('stop', service)
									? 'refresh'
									: actions.primary.operation === 'stop'
										? 'stop'
										: 'play'}
								size={13}
								spinning={actionActive('stop', service)}
							/>
						</button>
					</span>

					{#if actions.restart.kind !== 'hidden'}
						<span
							class="tooltip-anchor"
							data-tooltip={actions.restart.label}
						>
							<button
								class="overlay-button"
								type="button"
								aria-label={actions.restart.label}
								onmousedown={(event) => {
									if (!isPrimaryMouse(event)) return;
									onRestart(project, service);
								}}
								disabled={actionPending(service) || actions.restart.kind !== 'enabled'}
							>
								<Icon name="refresh" size={13} spinning={actionActive('restart', service)} />
							</button>
						</span>
					{/if}

					{#if actions.unpause.kind !== 'hidden'}
						<span
							class="tooltip-anchor"
							data-tooltip={actions.unpause.label}
						>
							<button
								class="overlay-button"
								type="button"
								aria-label={actions.unpause.label}
								onmousedown={(event) => {
									if (!isPrimaryMouse(event)) return;
									onUnpause(project, service);
								}}
								disabled={actions.unpause.kind !== 'enabled' || Boolean(servicePendingStatusLabel(service))}
							>
								<Icon name="play" size={13} />
							</button>
						</span>
					{/if}

					<span class="tooltip-anchor" data-tooltip={watchAction.label}>
						<button
							class="overlay-button"
							type="button"
							aria-label={watchAction.label}
							onmousedown={(event) => {
								if (!isPrimaryMouse(event)) return;
								onWatchingToggle(project, service);
							}}
							disabled={actionPending(service) || watchAction.kind === 'blocked'}
						>
							<Icon
								name={actionActive('watching', service)
									? 'refresh'
									: watchAction.kind === 'stop'
										? 'eye-off'
										: 'eye'}
								size={13}
								spinning={actionActive('watching', service)}
							/>
						</button>
					</span>
				</div>
			</div>
		{/each}
	{:else if servicesQuery.isLoading || !servicesQuery.isReady}
		<div class="service-row service-row-loading" aria-hidden="true">
			<div class="service-button service-button-loading">
				<span class="service-state service-state-loading">
					<Icon name="refresh" size={13} spinning={true} />
				</span>
			</div>
		</div>
	{:else}
		<div class="service-empty">No containers returned by /ps.</div>
	{/if}
</div>

<style>
	.service-list {
		margin-left: 1.9rem;
		padding: 0.08rem 0 0.28rem 0.68rem;
	}

	@container (max-width: 230px) {
		.service-list {
			margin-left: 1.25rem;
			padding: 0.08rem 0 0.28rem 0.42rem;
		}
	}

	.service-row {
		position: relative;
		display: flex;
		gap: 0.58rem;
		padding: 0.28rem 0;
		overflow: visible;
		border-radius: 0.55rem;
	}

	.service-row.selected::before {
		content: '';
		position: absolute;
		inset: 0 0 0 -7px;
		border-radius: 0.55rem;
		background: var(--app-control-hover);
		pointer-events: none;
	}

	.service-button {
		position: relative;
		z-index: 1;
		display: flex;
		width: 100%;
		min-width: 0;
		align-items: center;
		gap: 0.58rem;
		padding: 0.08rem 0.42rem 0.08rem 0;
		border: 0;
		background: transparent;
		color: inherit;
		cursor: pointer;
		text-align: left;
	}

	.service-state {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		color: #c66c6b;
	}

	.service-state-running {
		color: #73c37f;
	}

	.service-state-paused {
		color: #7fc4ea;
	}

	.service-state-exited {
		color: #c66c6b;
	}

	.service-state-pending {
		color: var(--app-text-muted);
	}

	.service-state-uncreated {
		color: var(--app-text-subtle);
	}

	.service-state-created {
		color: var(--app-text-muted);
	}

	.service-state-unknown {
		color: var(--app-text-muted);
	}

	.service-copy {
		display: flex;
		min-width: 0;
		align-items: baseline;
		gap: 0.42rem;
		font-size: 0.8rem;
		white-space: nowrap;
	}

	.service-title {
		display: inline-flex;
		min-width: 0;
		align-items: center;
		gap: 0.32rem;
		font-weight: 600;
		color: var(--app-text);
	}

	.service-title-text {
		min-width: 0;
		overflow: hidden;
		text-overflow: ellipsis;
	}

	.service-watch-indicator {
		display: inline-flex;
		flex: none;
		color: #1d9bf0;
	}

	.service-meta {
		display: inline-flex;
		min-width: 1rem;
		flex: none;
		align-items: center;
		justify-content: flex-end;
		margin-left: auto;
		color: var(--app-text-muted);
		transition: opacity 120ms ease;
	}

	.service-row:hover .service-meta,
	.service-row:focus-within .service-meta {
		visibility: hidden;
	}

	.service-status {
		flex: 1 1 auto;
		min-width: 0;
		overflow: hidden;
		text-overflow: ellipsis;
		color: var(--app-text-muted);
	}

	.health-tag {
		color: #7fe39a;
	}

	.row-actions {
		position: absolute;
		top: 50%;
		right: 0.32rem;
		z-index: 2;
		display: inline-flex;
		gap: 0.28rem;
		transform: translateY(-50%);
		opacity: 0;
		pointer-events: none;
		transition: opacity 120ms ease;
		z-index: 3;
	}

	.service-row:hover .row-actions,
	.service-row:focus-within .row-actions {
		opacity: 1;
		pointer-events: auto;
	}

	@media (hover: none) {
		.row-actions {
			position: static;
			transform: none;
			opacity: 1;
			pointer-events: auto;
		}
		.service-row {
			flex-wrap: wrap;
		}
	}

	.overlay-button {
		display: grid;
		height: 1.7rem;
		width: 1.7rem;
		place-items: center;
		border-radius: 0.5rem;
		border: 1px solid var(--app-border);
		background: var(--app-surface-raised);
		color: var(--app-text-muted);
		box-shadow: 0 10px 22px rgba(0, 0, 0, 0.32);
		cursor: pointer;
	}

	.overlay-button:hover:enabled {
		border-color: var(--app-border-strong);
		background: var(--app-surface-hover);
		color: var(--app-text);
	}

	.overlay-button:focus-visible {
		border-color: var(--app-border-strong);
		background: var(--app-surface-hover);
		color: var(--app-text);
	}

	.service-link {
		text-decoration: none;
	}

	.overlay-button:disabled {
		cursor: default;
		color: color-mix(in srgb, var(--app-text-muted) 55%, var(--app-surface-raised));
	}

	.tooltip-anchor,
	[data-tooltip]:not([data-tooltip='']) {
		position: relative;
	}

	.tooltip-anchor {
		display: inline-flex;
	}

	.tooltip-anchor[data-tooltip]::after,
	[data-tooltip]:not([data-tooltip=''])::after {
		content: attr(data-tooltip);
		position: absolute;
		display: block;
		box-sizing: border-box;
		isolation: isolate;
		mix-blend-mode: normal;
		backdrop-filter: none;
		-webkit-backdrop-filter: none;
		top: calc(100% + 0.42rem);
		bottom: auto;
		width: max-content;
		max-width: min(18rem, calc(100cqw - 1rem));
		padding: 0.36rem 0.52rem;
		border: 1px solid var(--app-border-strong);
		border-radius: 0.45rem;
		background: var(--app-bg) !important;
		box-shadow: 0 14px 34px rgba(0, 0, 0, 0.68);
		color: var(--app-text);
		font-size: 0.72rem;
		line-height: 1.2;
		white-space: pre-line;
		text-align: left;
		overflow-wrap: break-word;
		word-break: normal;
		opacity: 0;
		visibility: hidden;
		pointer-events: none;
		will-change: opacity, transform;
		transition:
			opacity 120ms ease,
			transform 120ms ease,
			visibility 0s linear 140ms;
		z-index: 20;
	}

	.tooltip-anchor[data-tooltip]:hover::after,
	[data-tooltip]:not([data-tooltip='']):hover::after {
		opacity: 1;
		visibility: visible;
		transition-delay: 650ms, 650ms, 650ms;
	}

	.tooltip-anchor[data-tooltip]:hover::after {
		left: auto;
		right: 0;
		transform: translateY(0);
	}

	[data-tooltip]:not([data-tooltip='']):hover::after {
		left: auto;
		right: 0;
		transform: translateY(0);
	}

	.row-tooltip-bubble {
		position: absolute;
		top: calc(100% + 0.42rem);
		left: 0;
		z-index: 40;
		display: block;
		box-sizing: border-box;
		width: max-content;
		max-width: min(18rem, calc(100cqw - 2.4rem));
		padding: 0.36rem 0.52rem;
		border: 1px solid var(--app-border-strong);
		border-radius: 0.45rem;
		background: var(--app-bg);
		box-shadow: 0 14px 34px rgba(0, 0, 0, 0.68);
		color: var(--app-text);
		font-size: 0.72rem;
		line-height: 1.2;
		white-space: pre-line;
		text-align: left;
		overflow-wrap: break-word;
		word-break: normal;
		opacity: 0;
		visibility: hidden;
		pointer-events: none;
		transform: translateY(-2px);
		transition:
			opacity 120ms ease,
			transform 120ms ease,
			visibility 0s linear 140ms;
	}

	.row-tooltip-trigger:hover + .row-tooltip-bubble {
		opacity: 1;
		visibility: visible;
		transform: translateY(0);
		transition-delay: 650ms, 650ms, 650ms;
	}

	.service-row:has(.row-actions:hover) .row-tooltip-bubble {
		opacity: 0;
		visibility: hidden;
		transform: translateY(-2px);
		transition-delay: 0s, 0s, 0s;
	}

	.tooltip-anchor[data-tooltip]::after,
	[data-tooltip]:not([data-tooltip=''])::after {
		transform: translateY(-2px);
	}

	.service-empty {
		display: grid;
		place-items: center;
		margin-right: 0.5rem;
		min-height: 2.3rem;
		border-radius: 0.8rem;
		background: var(--app-control);
		font-size: 0.74rem;
		color: var(--app-text-muted);
	}

	.service-row-loading {
		padding-right: 0.5rem;
	}

	.service-button-loading {
		padding-right: 0;
		cursor: default;
	}

	.service-state-loading {
		color: var(--app-text-subtle);
	}
</style>
