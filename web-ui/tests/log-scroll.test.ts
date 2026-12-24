import { strict as assert } from 'node:assert';
import { test } from 'node:test';
import { LOG_SCROLL_END_THRESHOLD_PX, LogScrollTracker } from '../src/lib/central/log-scroll.ts';

test('LogScrollTracker stays pinned when content grows before programmatic scroll completes', () => {
	const tracker = new LogScrollTracker();
	tracker.didScrollToEnd({ scrollTop: 700, scrollHeight: 1000, clientHeight: 300 });

	// A burst of log lines increases scrollHeight before rAF scrolls to the new end.
	const pinned = tracker.onScroll({ scrollTop: 700, scrollHeight: 1350, clientHeight: 300 });
	assert.equal(pinned, true);
	assert.equal(tracker.onContentChanged({ scrollTop: 700, scrollHeight: 1350, clientHeight: 300 }), true);
});

test('LogScrollTracker unpins immediately on upward user scroll and re-pins near the end buffer', () => {
	const tracker = new LogScrollTracker();
	tracker.didScrollToEnd({ scrollTop: 700, scrollHeight: 1000, clientHeight: 300 });

	tracker.markUserScrollIntent({ scrollTop: 700, scrollHeight: 1000, clientHeight: 300 }, -40);
	assert.equal(tracker.pinned, false);
	assert.equal(tracker.onContentChanged({ scrollTop: 500, scrollHeight: 1200, clientHeight: 300 }), false);

	// Still far from bottom: remains unpinned.
	tracker.onScroll({ scrollTop: 500, scrollHeight: 1200, clientHeight: 300 });
	assert.equal(tracker.pinned, false);

	// Scrolling within the end threshold buffer re-pins.
	const withinBufferTop = 1200 - 300 - (LOG_SCROLL_END_THRESHOLD_PX - 10);
	tracker.onScroll({ scrollTop: withinBufferTop, scrollHeight: 1200, clientHeight: 300 });
	assert.equal(tracker.pinned, true);
});

test('LogScrollTracker stays pinned when capped log list trims top rows and shrinks height', () => {
	const tracker = new LogScrollTracker();
	tracker.didScrollToEnd({ scrollTop: 1700, scrollHeight: 2000, clientHeight: 300 });

	// Trimming old entries at the top can clamp scrollTop down while height shrinks.
	const pinned = tracker.onScroll({ scrollTop: 1550, scrollHeight: 1920, clientHeight: 300 });
	assert.equal(pinned, true);
});

test('LogScrollTracker unpins when user drags scrollbar without content height change', () => {
	const tracker = new LogScrollTracker();
	tracker.didScrollToEnd({ scrollTop: 700, scrollHeight: 1000, clientHeight: 300 });

	tracker.markUserScrollIntent();
	const pinned = tracker.onScroll({ scrollTop: 400, scrollHeight: 1000, clientHeight: 300 });
	tracker.clearUserScrollIntent();
	assert.equal(pinned, false);
});
