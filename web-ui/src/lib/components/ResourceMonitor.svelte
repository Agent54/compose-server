<script lang="ts">
	import { resourcePressure, type ResourcePressure } from '$lib/central/resource-state';
	import type { ConnectionStatus } from '$lib/central/types';
	import Icon from './Icon.svelte';

	export type ResourceMonitorMetric = {
		label: string;
		value: string;
		tooltip: string;
		percent?: number;
		pressure?: ResourcePressure;
		onclick?: () => void;
	};

	export type ResourceMonitorGroup = {
		label: string;
		metrics: ResourceMonitorMetric[];
	};

	let {
		groups,
		refreshing,
		connectionStatus = 'connected',
		connectionDetail = '',
		autoRefreshPaused = false,
		onrefresh,
		ontoggleAutoRefresh
	}: {
		refreshing: boolean;
		connectionStatus?: ConnectionStatus;
		connectionDetail?: string;
		autoRefreshPaused?: boolean;
		onrefresh: () => void;
		ontoggleAutoRefresh?: () => void;
		groups: ResourceMonitorGroup[];
	} = $props();

	const uid = $props.id();
	let root: HTMLDivElement | undefined;
	let dismissed = $state(false);
	let pinned = $state(false);
	let pressedAt: number | undefined;

	const loading = $derived(refreshing || connectionStatus === 'connecting');

	const resourceWorstPressure = $derived.by((): ResourcePressure => {
		const pressures = groups.flatMap((group) =>
			group.metrics.map((metric) => metric.pressure ?? resourcePressure(metric.percent))
		);
		return pressures.includes('critical')
			? 'critical'
			: pressures.includes('warning')
				? 'warning'
				: 'normal';
	});

	const indicatorPressure = $derived.by((): ResourcePressure => {
		if (connectionStatus === 'error') return 'critical';
		return resourceWorstPressure;
	});

	const statusTitle = $derived.by(() => {
		if (connectionStatus === 'error') return 'Connection error';
		if (loading) return refreshing ? 'Refreshing…' : 'Connecting…';
		if (autoRefreshPaused) return 'Updates paused';
		return 'Connected';
	});

	function dismiss() {
		dismissed = true;
		pinned = false;
		pressedAt = undefined;
	}
</script>

<svelte:window
	onkeydown={(event) => {
		if (event.key === 'Escape') dismiss();
	}}
	onpointerdown={(event) => {
		if (!root?.contains(event.target as Node)) dismiss();
	}}
	onpointerup={() => {
		if (pressedAt !== undefined && performance.now() - pressedAt >= 500) dismiss();
		pressedAt = undefined;
	}}
	onpointercancel={dismiss}
	onblur={dismiss}
/>

<div
	class="monitor"
	class:dismissed
	class:pinned
	{@attach (element) => {
		root = element;
		return () => {
			root = undefined;
		};
	}}
>
	<button
		class="trigger"
		type="button"
		aria-label={`${statusTitle}; ${refreshing ? 'refreshing' : 'click to refresh'} and view monitoring (${indicatorPressure})`}
		aria-describedby={uid}
		aria-expanded={pinned}
		aria-busy={loading}
		onpointerenter={() => {
			dismissed = false;
		}}
		onfocus={() => {
			dismissed = false;
		}}
		onblur={(event) => {
			if (!root?.contains(event.relatedTarget as Node | null)) pinned = false;
		}}
		onpointerdown={(event) => {
			if (event.button !== 0 || !event.isPrimary) return;
			event.preventDefault();
			event.currentTarget.focus();
			if (pinned) dismiss();
			else {
				dismissed = false;
				pinned = true;
				pressedAt = performance.now();
			}
			if (!refreshing) onrefresh();
		}}
		onclick={(event) => {
			if (event.detail !== 0) return;
			if (pinned) dismiss();
			else {
				dismissed = false;
				pinned = true;
			}
			if (!refreshing) onrefresh();
		}}
	>
		{#if loading}
			<Icon name="refresh" size={13} spinning />
		{:else if autoRefreshPaused}
			<span class="paused-mark" data-pressure={indicatorPressure} aria-hidden="true">
				<Icon name="pause" size={11} stroke={2.4} />
			</span>
		{:else}
			<span class="dot" data-pressure={indicatorPressure} aria-hidden="true"></span>
		{/if}
	</button>
	<div class="popover" id={uid} role="region" aria-label="Status and resource monitoring">
		<section class="status-section" aria-label="Connection status">
			<div class="status-row">
				<div class="status-label">
					{#if loading}
						<Icon name="refresh" size={12} spinning />
					{:else if autoRefreshPaused}
						<span class="paused-mark" data-pressure={indicatorPressure} aria-hidden="true">
							<Icon name="pause" size={10} stroke={2.4} />
						</span>
					{:else}
						<span
							class="dot"
							data-pressure={connectionStatus === 'error' ? 'critical' : 'normal'}
							aria-hidden="true"
						></span>
					{/if}
					<strong>{statusTitle}</strong>
				</div>
				<div class="status-actions">
					{#if ontoggleAutoRefresh}
						<button
							type="button"
							class="popover-control"
							aria-pressed={autoRefreshPaused}
							onclick={ontoggleAutoRefresh}
						>
							{autoRefreshPaused ? 'Resume' : 'Pause'}
						</button>
					{/if}
					<button
						type="button"
						class="popover-control"
						disabled={refreshing}
						onclick={onrefresh}
					>
						Refresh
					</button>
				</div>
			</div>
			{#if connectionStatus === 'error' && connectionDetail}
				<p class="status-detail">{connectionDetail}</p>
			{/if}
		</section>
		{#each groups as group (group.label)}
			<section aria-label={group.label}>
				<h3>{group.label}</h3>
				<div class="metric-list">
					{#each group.metrics as metric (metric.label)}
						{#if metric.onclick}
							<button
								type="button"
								class="metric metric-button"
								onclick={() => {
									dismiss();
									metric.onclick?.();
								}}
							>
								<span class="metric-name">
									<span
										class="dot"
										data-pressure={metric.pressure ?? resourcePressure(metric.percent)}
										aria-hidden="true"
									></span>
									{metric.label}
								</span>
								<span class="metric-value">
									<span>{metric.value}</span>
									<Icon name="chevron" size={11} />
								</span>
							</button>
						{:else}
							<div class="metric">
								<span class="metric-name">
									<span
										class="dot"
										data-pressure={metric.pressure ?? resourcePressure(metric.percent)}
										aria-hidden="true"
									></span>
									{metric.label}
								</span>
								<span class="metric-value">{metric.value}</span>
							</div>
						{/if}
					{/each}
				</div>
			</section>
		{/each}
	</div>
</div>

<style>
	.monitor {
		position: relative;
		display: inline-flex;
		flex: none;
	}
	.trigger {
		display: grid;
		place-items: center;
		width: 1.75rem;
		height: 1.75rem;
		padding: 0;
		border: 0;
		border-radius: 0.35rem;
		background: transparent;
		color: var(--app-text-muted);
		cursor: pointer;
	}
	.trigger:hover {
		background: var(--app-control-hover);
	}
	.trigger:focus-visible {
		outline: 2px solid var(--app-text-muted);
		outline-offset: 2px;
	}
	.dot {
		width: 0.45rem;
		height: 0.45rem;
		flex: none;
		border-radius: 50%;
		background: #67bf91;
	}
	.dot[data-pressure='warning'] {
		background: #d9a441;
	}
	.dot[data-pressure='critical'] {
		background: #dc625f;
	}
	.paused-mark {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		color: var(--app-text-muted);
	}
	.paused-mark[data-pressure='warning'] {
		color: #d9a441;
	}
	.paused-mark[data-pressure='critical'] {
		color: #dc625f;
	}
	.popover {
		display: none;
		position: absolute;
		top: 100%;
		right: 0;
		z-index: 40;
		width: min(19.5rem, calc(100vw - 1.5rem));
		max-height: calc(100dvh - 4rem);
		overflow: auto;
		padding: 0.75rem;
		border: 1px solid var(--app-border-strong);
		border-radius: 0.5rem;
		background: var(--app-bg);
		box-shadow: 0 4px 16px #0005;
		color: var(--app-text);
		font-size: 0.7rem;
	}
	.monitor:not(.dismissed):hover .popover,
	.monitor:not(.dismissed):focus-within .popover,
	.monitor.pinned .popover {
		display: block;
	}
	.status-section {
		padding-bottom: 0.65rem;
		border-bottom: 1px solid var(--app-border);
	}
	.status-row {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 0.5rem;
	}
	.status-label {
		display: inline-flex;
		align-items: center;
		gap: 0.45rem;
		min-width: 0;
		color: var(--app-text);
	}
	.status-label strong {
		font-size: 0.72rem;
		font-weight: 600;
	}
	.status-actions {
		display: inline-flex;
		align-items: center;
		gap: 0.3rem;
		flex: none;
	}
	.popover-control {
		border: 1px solid var(--app-border);
		border-radius: 0.4rem;
		background: var(--app-control);
		color: var(--app-text-muted);
		padding: 0.18rem 0.45rem;
		font-size: 0.66rem;
		font-weight: 600;
		cursor: pointer;
	}
	.popover-control:hover:enabled {
		border-color: var(--app-border-strong);
		background: var(--app-control-hover);
		color: var(--app-text);
	}
	.popover-control:disabled {
		opacity: 0.45;
		cursor: default;
	}
	.status-detail {
		margin: 0.4rem 0 0;
		color: #f28a86;
		font-size: 0.66rem;
		line-height: 1.35;
		overflow-wrap: anywhere;
	}
	section + section {
		margin-top: 0.75rem;
	}
	h3 {
		margin: 0 0 0.4rem;
		color: var(--app-text-subtle);
		font-size: 0.65rem;
		text-transform: uppercase;
	}
	.metric-list {
		margin: 0;
	}
	.metric {
		display: flex;
		align-items: baseline;
		justify-content: space-between;
		gap: 0.75rem;
		padding: 0.2rem 0;
	}
	.metric-button {
		border: 0;
		border-radius: 0.35rem;
		background: transparent;
		color: inherit;
		font: inherit;
		padding: 0.24rem 0.35rem;
		margin: 0 -0.35rem;
		width: calc(100% + 0.7rem);
		cursor: pointer;
		text-align: left;
		align-items: center;
	}
	.metric-button:hover,
	.metric-button:focus-visible {
		background: var(--app-control-hover);
	}
	.metric-name {
		display: flex;
		align-items: center;
		gap: 0.45rem;
		color: var(--app-text-muted);
	}
	.metric-value {
		margin: 0;
		display: inline-flex;
		align-items: center;
		gap: 0.25rem;
		text-align: right;
		font-weight: 700;
	}
</style>
