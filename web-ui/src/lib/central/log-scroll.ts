export const LOG_SCROLL_END_THRESHOLD_PX = 64;

export type ScrollMetrics = {
	scrollTop: number;
	scrollHeight: number;
	clientHeight: number;
};

export class LogScrollTracker {
	pinned = true;
	private lastScrollTop = 0;
	private lastScrollHeight = 0;
	private userInteracting = false;
	private readonly threshold: number;

	constructor(threshold = LOG_SCROLL_END_THRESHOLD_PX) {
		this.threshold = threshold;
	}

	isAtEnd(metrics: ScrollMetrics): boolean {
		return metrics.scrollHeight - metrics.scrollTop - metrics.clientHeight <= this.threshold;
	}

	markUserScrollIntent(metrics?: ScrollMetrics, deltaY?: number): void {
		this.userInteracting = true;
		if (
			deltaY !== undefined &&
			deltaY < 0 &&
			metrics &&
			metrics.scrollHeight > metrics.clientHeight
		) {
			this.pinned = false;
		}
	}

	clearUserScrollIntent(): void {
		this.userInteracting = false;
	}

	onScroll(metrics: ScrollMetrics): boolean {
		if (this.isAtEnd(metrics)) {
			this.pinned = true;
			this.userInteracting = false;
		} else {
			const scrolledUp = metrics.scrollTop < this.lastScrollTop - 1;
			const contentGrew = metrics.scrollHeight > this.lastScrollHeight;
			const contentShrank = metrics.scrollHeight < this.lastScrollHeight;

			if (this.userInteracting) {
				this.pinned = false;
			} else if (scrolledUp && !contentShrank) {
				this.pinned = false;
			} else if (!contentGrew && !contentShrank && metrics.scrollTop !== this.lastScrollTop) {
				this.pinned = false;
			}
		}

		this.lastScrollTop = metrics.scrollTop;
		this.lastScrollHeight = metrics.scrollHeight;
		return this.pinned;
	}

	onContentChanged(metrics: ScrollMetrics): boolean {
		if (!this.pinned) {
			this.lastScrollTop = metrics.scrollTop;
			this.lastScrollHeight = metrics.scrollHeight;
			return false;
		}
		return true;
	}

	didScrollToEnd(metrics: ScrollMetrics): void {
		this.lastScrollTop = metrics.scrollTop;
		this.lastScrollHeight = metrics.scrollHeight;
	}
}

export function keepOutputPinned(node: HTMLElement) {
	const tracker = new LogScrollTracker();
	let animationFrame = 0;

	const readMetrics = (): ScrollMetrics => ({
		scrollTop: node.scrollTop,
		scrollHeight: node.scrollHeight,
		clientHeight: node.clientHeight
	});

	const applyScrollToEnd = () => {
		if (!tracker.pinned) return;
		node.scrollTop = node.scrollHeight;
		tracker.didScrollToEnd(readMetrics());
	};

	const scheduleScrollToEnd = () => {
		if (!tracker.onContentChanged(readMetrics())) return;
		applyScrollToEnd();
		window.cancelAnimationFrame(animationFrame);
		animationFrame = window.requestAnimationFrame(() => {
			applyScrollToEnd();
		});
	};

	const handleScroll = () => {
		tracker.onScroll(readMetrics());
	};

	const handleWheel = (event: WheelEvent) => {
		if (event.deltaY < 0) {
			tracker.markUserScrollIntent(readMetrics(), event.deltaY);
		}
	};

	const handlePointerDown = () => {
		tracker.markUserScrollIntent();
	};

	const handlePointerUp = () => {
		tracker.clearUserScrollIntent();
	};

	const handleKeyDown = (event: KeyboardEvent) => {
		if (event.key === 'ArrowUp' || event.key === 'PageUp' || event.key === 'Home') {
			tracker.markUserScrollIntent(readMetrics(), -1);
		}
	};

	const mutationObserver = new MutationObserver(scheduleScrollToEnd);
	const resizeObserver =
		typeof ResizeObserver !== 'undefined' ? new ResizeObserver(scheduleScrollToEnd) : null;

	node.addEventListener('scroll', handleScroll, { passive: true });
	node.addEventListener('wheel', handleWheel, { passive: true });
	node.addEventListener('pointerdown', handlePointerDown, { passive: true });
	node.addEventListener('touchstart', handlePointerDown, { passive: true });
	node.addEventListener('keydown', handleKeyDown);
	window.addEventListener('pointerup', handlePointerUp, { passive: true });
	window.addEventListener('touchend', handlePointerUp, { passive: true });
	mutationObserver.observe(node, { childList: true, subtree: true, characterData: true });
	resizeObserver?.observe(node);
	scheduleScrollToEnd();

	return {
		destroy() {
			window.cancelAnimationFrame(animationFrame);
			mutationObserver.disconnect();
			resizeObserver?.disconnect();
			node.removeEventListener('scroll', handleScroll);
			node.removeEventListener('wheel', handleWheel);
			node.removeEventListener('pointerdown', handlePointerDown);
			node.removeEventListener('touchstart', handlePointerDown);
			node.removeEventListener('keydown', handleKeyDown);
			window.removeEventListener('pointerup', handlePointerUp);
			window.removeEventListener('touchend', handlePointerUp);
		}
	};
}
