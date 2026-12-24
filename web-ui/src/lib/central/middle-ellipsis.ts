export function splitMiddleEllipsis(text: string): { start: string; end: string } {
	const chars = Array.from(text);
	if (chars.length < 8) {
		return { start: text, end: '' };
	}

	// Preserve the final segment for paths when it fits cleanly as a suffix.
	const lastSlash = text.lastIndexOf('/');
	if (lastSlash > 0 && lastSlash < text.length - 1) {
		const tail = text.slice(lastSlash);
		const tailLen = Array.from(tail).length;
		if (tailLen >= 4 && tailLen <= 24 && tailLen <= Math.floor(chars.length * 0.55)) {
			return { start: text.slice(0, lastSlash), end: tail };
		}
	}

	const endLen = Math.min(18, Math.max(4, Math.floor(chars.length * 0.4)));
	const splitIndex = chars.length - endLen;
	return {
		start: chars.slice(0, splitIndex).join(''),
		end: chars.slice(splitIndex).join('')
	};
}
