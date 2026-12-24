<script lang="ts">
	import { splitMiddleEllipsis } from '$lib/central/middle-ellipsis';

	let {
		text,
		class: className = ''
	}: {
		text: string;
		class?: string;
	} = $props();

	const uid = $props.id();
	const parts = $derived(splitMiddleEllipsis(text));
	let host = $state<HTMLSpanElement | undefined>(undefined);
	let visible = $state(false);
	let position = $state({ left: 12, top: 0, maxWidth: 512, above: false });
	let showTimer: ReturnType<typeof setTimeout> | undefined;

	function updatePosition() {
		if (!host || typeof window === 'undefined') return;
		const rect = host.getBoundingClientRect();
		const margin = 12;
		const availableWidth = Math.max(160, window.innerWidth - margin * 2);
		const targetWidth = Math.min(512, availableWidth);
		const left = Math.max(margin, Math.min(rect.left, window.innerWidth - targetWidth - margin));
		const maxWidth = Math.min(512, Math.max(160, window.innerWidth - left - margin));
		const spaceBelow = window.innerHeight - rect.bottom;
		const above = spaceBelow < 72 && rect.top > 72;
		const top = above ? rect.top - 8 : rect.bottom + 8;
		position = { left, top, maxWidth, above };
	}

	function scheduleShow() {
		if (!text) return;
		clearTimeout(showTimer);
		showTimer = setTimeout(() => {
			updatePosition();
			visible = true;
		}, 240);
	}

	function hide() {
		clearTimeout(showTimer);
		showTimer = undefined;
		visible = false;
	}

	$effect(() => {
		if (!visible || typeof window === 'undefined') return;
		window.addEventListener('scroll', hide, true);
		window.addEventListener('resize', hide);
		return () => {
			window.removeEventListener('scroll', hide, true);
			window.removeEventListener('resize', hide);
		};
	});

	$effect(() => {
		return () => {
			clearTimeout(showTimer);
		};
	});
	function attachTooltipHost(node: HTMLSpanElement) {
		host = node;
		node.addEventListener('pointerenter', scheduleShow);
		node.addEventListener('pointerleave', hide);
		node.addEventListener('focusin', scheduleShow);
		node.addEventListener('focusout', hide);
		return () => {
			host = undefined;
			node.removeEventListener('pointerenter', scheduleShow);
			node.removeEventListener('pointerleave', hide);
			node.removeEventListener('focusin', scheduleShow);
			node.removeEventListener('focusout', hide);
		};
	}
</script>

<svelte:window
	onkeydown={(event) => {
		if (event.key === 'Escape') hide();
	}}
/>

<span
	{@attach attachTooltipHost}
	class={`middle-ellipsis-host ${className}`.trim()}
	aria-describedby={visible ? uid : undefined}
>
	<span class="middle-ellipsis">
		<span class="middle-ellipsis-start">{parts.start}</span>{#if parts.end}<span
				class="middle-ellipsis-end"><span>{parts.end}</span></span
			>{/if}
	</span>
	{#if visible && text}
		<span
			id={uid}
			class="styled-tooltip"
			class:above={position.above}
			role="tooltip"
			style={`left:${position.left}px;top:${position.top}px;max-width:${position.maxWidth}px;`}
		>
			{text}
		</span>
	{/if}
</span>

<style>
	.middle-ellipsis-host {
		display: inline-flex;
		flex: 1 1 auto;
		min-width: 0;
		max-width: 100%;
		align-items: center;
	}

	.middle-ellipsis {
		display: inline-flex;
		min-width: 0;
		max-width: 100%;
		white-space: nowrap;
	}

	.middle-ellipsis-start {
		flex: 0 1 auto;
		min-width: 0;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: pre;
	}

	.middle-ellipsis-end {
		display: inline-flex;
		justify-content: flex-end;
		flex: 0 0 auto;
		max-width: 50%;
		min-width: 0;
		overflow: hidden;
	}

	.middle-ellipsis-end > span {
		flex: none;
		white-space: pre;
	}

	.styled-tooltip {
		position: fixed;
		z-index: 80;
		padding: 0.42rem 0.6rem;
		border: 1px solid var(--app-border-strong);
		border-radius: 0.45rem;
		background: var(--app-bg);
		box-shadow: 0 14px 34px rgba(0, 0, 0, 0.68);
		color: var(--app-text);
		font-size: 0.72rem;
		font-weight: 500;
		line-height: 1.3;
		white-space: normal;
		overflow-wrap: anywhere;
		text-align: left;
		pointer-events: none;
	}

	.styled-tooltip.above {
		transform: translateY(-100%);
	}
</style>
