import type { ComposeProject } from './types';

type ProjectRow = { project: ComposeProject; path: string };
type ProjectSection = { name?: string; rows: ProjectRow[]; expanded: boolean };

// Keep each group at its first member's position in the current sort order.
// A static name matching a group title remains a separate project.
export function projectSections(projects: ComposeProject[], query = '', collapsed?: ReadonlySet<string>): ProjectSection[] {
	const filter = query.trim().toLowerCase();
	const sections: ProjectSection[] = [];
	const groups = new Map<string, ProjectSection>();
	for (const project of projects) {
		let section = project.group && groups.get(project.group);
		if (!section) {
			section = { rows: [], expanded: true };
			sections.push(section);
			if (project.group) groups.set(project.group, section);
		}
		section.rows.push({ project, path: '' });
	}

	for (const [name, section] of groups) {
		if (section.rows.length < 2) continue;
		section.name = name;
		section.expanded = !!filter || !collapsed?.has(name);
		const paths = section.rows.map(({ project }) => project.path.split(',')[0].trim().split('/'));
		let common = 0;
		while (paths.every((path) => common < path.length - 1 && path[common] === paths[0][common])) {
			common++;
		}
		section.rows.forEach((row, index) => {
			row.path = paths[index].slice(common).join('/');
		});
	}
	// Use the entire group to determine the shared prefix, even while searching.
	if (!filter) return sections;
	for (const section of sections) {
		if (section.name?.toLowerCase().includes(filter)) continue;
		section.rows = section.rows.filter(
			({ project }) =>
				project.name.toLowerCase().includes(filter) || project.path.toLowerCase().includes(filter)
		);
	}
	return sections.filter((section) => section.rows.length);
}
