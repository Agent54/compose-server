<script lang="ts">
	import { browser } from '$app/environment';
	import { eq } from '@tanstack/db';
	import { useLiveQuery } from '@tanstack/svelte-db';
	import { onMount, tick } from 'svelte';
	import { SvelteSet } from 'svelte/reactivity';

	import Icon from '$lib/components/Icon.svelte';
	import MiddleEllipsis from '$lib/components/MiddleEllipsis.svelte';
	import ProjectServicesList from '$lib/components/ProjectServicesList.svelte';
	import ShellLink from '$lib/components/ShellLink.svelte';
	import ResourceMonitor from '$lib/components/ResourceMonitor.svelte';
	import { keepOutputPinned } from '$lib/central/log-scroll';
	import { projectSections } from '$lib/central/project-groups';
	import { containerShellTarget, shellActionLabel } from '$lib/shell/launch';
	import {
		buildTitle,
		isReplacementBuild,
		latestBuildFailure,
		mergeBuilds
	} from '$lib/central/build-state';
	import {
		composeActionPath,
		getProjectActions,
		getServiceActions,
		normalizeProjectStatusState,
		projectStates,
		isProjectWatchActive,
		isServiceIndependentlyWatched
	} from '$lib/central/service-actions';
	import {
		hasActiveAction,
		ServiceActionTracker,
		type ServiceAction
	} from '$lib/central/action-state';
	import { vmDiskMetrics, vmHostMetrics } from '$lib/central/vm-resource-metrics';
	import {
		fileDescriptorUrl, pollFileDescriptors, serviceDescriptorMetric, serviceWatcherMetric, vmDescriptorMetric,
		type FileDescriptorSnapshot
	} from '$lib/central/file-descriptors';
	import DiskUsagePage from '$lib/components/DiskUsagePage.svelte';
	import RuntimeMemoryWarning from '$lib/components/RuntimeMemoryWarning.svelte';
	import RuntimeCachePressureWarning from '$lib/components/RuntimeCachePressureWarning.svelte';
	import {
		buildCompletion,
		parseOutputMessage,
		readBuildOutput,
		readMultiplexedBuildStream,
		StreamHttpError,
		type OutputMessage
	} from '$lib/central/output-stream';
	import {
		diskBuildFailures,
		memoryBuildFailures,
		type ResourcePressure
	} from '$lib/central/resource-state';
	import {
		allBuildsStreamUrl,
		appendLog,
		areProjectServicesStoppedWithoutError,
		buildsCollection,
		checkHealth,
		composeLogsStreamUrl,
		composeServiceLink,
		executeProjectCommand,
		type ComposeBuild,
		killProjectProcess,
		loadProjectConfig,
		loadBuilds,
		loadProjectProcesses,
		loadProjectResources,
		loadRuntimeStatus,
		loadSystemInfo,
		type ComposeProcessSnapshot,
		type ComposeProject,
		type ComposeService,
		type LocalSettings,
		type LogEntry,
		type ProjectResources,
		type ResourceLimits,
		type ResourceUsage,
		type ResourceUtilization,
		type RuntimeStatus,
		type UiState,
		hydrateBuilds,
		hydrateProjects,
		hasFailedServicesOutsideTransition,
		invalidateProjectServices,
		isProjectRestarting,
		isServiceRestarting,
		logsCollection,
		pauseServices,
		projectsCollection,
		projectHasRunningBuild,
		projectStateRank,
		refreshProjectsFromServer,
		removeServices,
		resolveBuildStreamUrl,
		reloadProjectServices,
		restartServices,
		selectContainer,
		selectProject,
		settingsCollection,
		servicesCollection,
		serviceCanStreamLogs,
		serviceLogPendingMessage,
		servicePendingStatus,
		serviceStateRank,
		projectPendingStatus,
		setConnectionState,
		setProjectExpanded,
		setSidebarWidth,
		stopProjectWatch,
		stopServices,
		startContainer,
		startProject,
		startServices,
		uiStateCollection,
		unpauseServices,
		updateUiState
	} from '$lib/central';

	type ProcessField = {
		label: string;
		value: string;
	};

	type ParsedCommand = {
		raw: string;
		commandName: string;
		commandPath: string;
		argString: string;
	};

	type ContextMenuItem = {
		label: string;
		action: () => void;
		disabled?: boolean;
		danger?: boolean;
	};

	type ContextMenuState = {
		x: number;
		y: number;
		items: ContextMenuItem[];
	};

	type BuildStreamEntry = {
		id: string;
		buildId: string;
		projectId: string;
		time: string;
		source: string;
		stream: string;
		message: string;
	};

	type ServiceLogEntry = {
		id: string;
		projectId: string;
		serviceId: string;
		time: string;
		source: string;
		stream: string;
		message: string;
		isError: boolean;
		isCommand?: boolean;
		commandStatus?: 'running' | 'succeeded' | 'failed';
		execId?: string;
	};

	type ConfigPanelState = {
		open: boolean;
		loading: boolean;
		error: string;
		content: string;
	};

	type Toast = {
		id: string;
		level: 'ok' | 'info' | 'warn' | 'error';
		title: string;
		message: string;
	};

	type ResourceMetric = {
		label: string;
		value: string;
		tooltip: string;
		percent?: number;
		pressure?: ResourcePressure;
		descriptor?: boolean;
		onclick?: () => void;
	};

	type HashSelection = {
		projectId: string;
		serviceId: string;
	};

	const DEFAULT_SIDEBAR_WIDTH = 352;
	const MIN_SIDEBAR_WIDTH = 188;
	const MIN_PANEL_WIDTH = 320;
	const MAX_SIDEBAR_WIDTH = 560;

	let serviceQueryEpoch = $state(0);
	let searchExpanded = $state(false);
	let searchInput: HTMLInputElement | null = null;
	let dragSidebarWidth = $state<number | null>(null);
	let mainViewOpen = $state(browser && Boolean(parseSelectionHash(window.location.hash)));
	let sidebarReturnFocus: HTMLElement | null = null;

	function openMainView() {
		if (!window.matchMedia('(max-width: 700px)').matches || mainViewOpen) return;
		mainViewOpen = true;
		void focusMainView();
	}

	async function focusMainView() {
		if (!window.matchMedia('(max-width: 700px)').matches) return;
		sidebarReturnFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
		await tick();
		document.getElementById('main-back-button')?.focus({ preventScroll: true });
	}

	function backToProjects() {
		mainViewOpen = false;
		contextMenu = null;
		if (diskPageOpen) closeDiskUsage();
		else void focusSidebar();
	}

	async function focusSidebar() {
		await tick();
		if (sidebarReturnFocus?.isConnected) sidebarReturnFocus.focus({ preventScroll: true });
	}
	let buildStreamEntries = $state<BuildStreamEntry[]>([]);
	let serviceLogEntries = $state<Record<string, ServiceLogEntry[]>>({});
	let serviceLogStreamErrors = $state<Record<string, string>>({});
	let serviceLogPanels = $state<Record<string, boolean>>({});
	let serviceLogErrorFilters = $state<Record<string, boolean>>({});
	let serviceCommandInputs = $state<Record<string, string>>({});
	let serviceCommandBusy = $state<Record<string, boolean>>({});
	let processPanels = $state<Record<string, boolean>>({});
	let configPanels = $state<Record<string, ConfigPanelState>>({});
	let buildPanels = $state<Record<string, boolean>>({});
	let buildErrorFilters = $state<Record<string, boolean>>({});
	let toasts = $state<Toast[]>([]);
	let toastSequence = 0;
	const buildStreamControllers = new Map<string, AbortController>();
	const capturedBuilds = new Set<string>();
	const buildCompletionWaiters = new Map<string, Set<(status: 'succeeded' | 'failed') => void>>();
	const MAX_FALLBACK_LIVE_BUILD_STREAMS = 2;
	let allBuildsStreamController: AbortController | null = null;
	let allBuildsStreamSupported = true;
	let allBuildsStreamReconnectTimer: number | null = null;
	let completedBuildSyncController: AbortController | null = null;
	let completedBuildSyncActive = false;
	let buildStreamErrors = $state<Record<string, string>>({});
	let buildHistoryError = $state('');
	let refreshingBuilds = false;
	let disposed = false;
	const watchEventSources = new Map<string, { source: EventSource; scopeKey: string }>();
	const serviceLogEventSources = new Map<string, EventSource>();
	const execCommandLogEntries = new Map<string, { key: string; entryId: string }>();
	const pendingExecCompletions = new Map<string, number>();
	const watchBuildIds = new Map<string, string>();

	const uiQuery = useLiveQuery((q) => q.from({ ui: uiStateCollection }));
	const projectsQuery = useLiveQuery((q) => q.from({ projects: projectsCollection }));
	const settingsQuery = useLiveQuery((q) => q.from({ settings: settingsCollection }));
	const buildsQuery = useLiveQuery((q) => q.from({ builds: buildsCollection }));
	const allLogsQuery = useLiveQuery((q) => q.from({ logs: logsCollection }));

	const uiState = $derived((uiQuery.data?.[0] as UiState | undefined) ?? undefined);
	const selectedProjectId = $derived(uiState?.selectedProjectId ?? '');
	const selectedContainerId = $derived(uiState?.selectedContainerId ?? '');
	const autoRefreshPaused = $derived(uiState?.autoRefreshPaused ?? false);
	const hasFilter = $derived((uiState?.filter ?? '').trim().length > 0);
	const searchOpen = $derived(searchExpanded || hasFilter);
	const settings = $derived((settingsQuery.data?.[0] as LocalSettings | undefined) ?? undefined);
	const expandedProjectIdList = $derived((settings?.expandedProjectIds ?? []).slice().sort());
	const expandedProjectIds = $derived(new Set(expandedProjectIdList));
	const sidebarServicesQuery = useLiveQuery(
		(q) => q.from({ services: servicesCollection }),
		[() => expandedProjectIdList.join('|'), () => serviceQueryEpoch]
	);
	const sidebarServices = $derived((sidebarServicesQuery.data ?? []) as ComposeService[]);
	const sidebarWidth = $derived(dragSidebarWidth ?? settings?.sidebarWidth ?? DEFAULT_SIDEBAR_WIDTH);
	const builds = $derived.by((): ComposeBuild[] => {
		const entries = [...((buildsQuery.data ?? []) as ComposeBuild[])];
		return entries.sort((left, right) => {
			const leftTime = Date.parse(left.startedAt || '') || 0;
			const rightTime = Date.parse(right.startedAt || '') || 0;
			return rightTime - leftTime;
		});
	});

	const allLogs = $derived((allLogsQuery.data ?? []) as LogEntry[]);
	const memoryBuildFailure = $derived(memoryBuildFailures(builds, buildStreamEntries)[0]);
	const diskBuildFailure = $derived(diskBuildFailures(builds, buildStreamEntries)[0]);

	function compareProjects(
		left: ComposeProject,
		right: ComposeProject,
		sortBy: UiState['sortBy']
	) {
		if (sortBy === 'path') {
			return left.path.localeCompare(right.path) || left.name.localeCompare(right.name);
		}

		if (sortBy === 'name') {
			return left.name.localeCompare(right.name) || left.path.localeCompare(right.path);
		}

		const leftState = projectAggregateState(left);
		const rightState = projectAggregateState(right);

		return (
			projectStateRank(leftState, projectPendingStatusLabel(left)) -
				projectStateRank(rightState, projectPendingStatusLabel(right)) ||
			right.containerCount - left.containerCount ||
			left.name.localeCompare(right.name)
		);
	}

	const projects = $derived.by((): ComposeProject[] => {
		const entries = [...((projectsQuery.data ?? []) as ComposeProject[])];
		return entries.sort((left, right) => compareProjects(left, right, uiState?.sortBy ?? 'status'));
	});

	const collapsedGroups = new SvelteSet<string>();
	const sections = $derived(projectSections(projects, uiState?.filter, collapsedGroups));
	const visibleProjects = $derived(sections.flatMap(({ rows }) => rows.map(({ project }) => project)));

	const selectedProject = $derived.by(
		() => visibleProjects.find((project) => project.id === selectedProjectId) ?? visibleProjects[0]
	);
	const selectedProjectServicesQuery = useLiveQuery(
		(q) =>
			q
				.from({ services: servicesCollection })
				.where(({ services }) => eq(services.projectId, selectedProjectId || '__none__'))
				.orderBy(({ services }) => services.serviceName)
				.orderBy(({ services }) => services.containerName),
		[() => selectedProjectId, () => serviceQueryEpoch]
	);

	const selectedServices = $derived(
		(selectedProjectServicesQuery.data ?? []) as ComposeService[]
	);
	const selectedContainer = $derived(
		selectedContainerId
			? selectedServices.find((service) => service.id === selectedContainerId)
			: undefined
	);
	const selectedProjectBuilds = $derived(
		selectedProject
			? [
					...new Map(
						builds
							.filter(
								(build) =>
									build.projectId === selectedProject.id || build.projectName === selectedProject.name
							)
							.map((build) => [build.id, build] as const)
					).values()
				]
			: []
	);
	const selectedLogs = $derived(
		selectedProject ? allLogs.filter((entry) => entry.projectId === selectedProject.id).slice().reverse() : []
	);
	let refreshing = $state(false);
	let activeActions = $state<ServiceAction[]>([]);
	const actionTracker = new ServiceActionTracker((active) => {
		activeActions = active;
	});

	function actionPending(project: ComposeProject, service?: ComposeService) {
		return hasActiveAction(activeActions, { projectId: project.id, serviceId: service?.id });
	}

	function actionActive(
		kind: ServiceAction['kind'], project: ComposeProject, service?: ComposeService
	) {
		return hasActiveAction(activeActions, { projectId: project.id, serviceId: service?.id }, kind);
	}

	function startActionDisabled(project: ComposeProject) {
		return Boolean(projectPendingStatusLabel(project)) || projectConfigBroken(project);
	}
	let topLoading = $state(false);
	let topError = $state('');
	let processSnapshots = $state<ComposeProcessSnapshot[]>([]);
	let systemInfo = $state<Record<string, unknown> | null>(null);
	let systemResourcesRefreshing = false;
	let runtimeStatus = $state<RuntimeStatus | null>(null);
	let descriptorReading = $state<{ scope: string; snapshot: FileDescriptorSnapshot | null } | null>(null);
	let diskPageOpen = $state(browser && window.location.hash === '#disk-usage');
	function openDiskUsage() {
		if (diskPageOpen) return;
		if (!mainViewOpen) void focusMainView();
		diskPageOpen = true;
		window.history.pushState(null, '', '#disk-usage');
	}
	function closeDiskUsage() {
		diskPageOpen = false;
		if (window.matchMedia('(max-width: 700px)').matches) {
			mainViewOpen = false;
			void focusSidebar();
		}
		writeSelectionHash(selectedProjectId, selectedContainerId);
		if (!selectedProjectId) window.history.replaceState(null, '', window.location.pathname + window.location.search);
	}
	let projectResources = $state<ProjectResources | null>(null);
	let pendingHashSelection = $state<HashSelection | null>(
		browser ? parseSelectionHash(window.location.hash) : null
	);
	let contextMenu = $state<ContextMenuState | null>(null);
	const ACTION_SETTLE_ATTEMPTS = 8;
	const ACTION_SETTLE_DELAY_MS = 350;
	const LS_POLL_INTERVAL_MS = 10_000;

	function parseSelectionHash(hash: string): HashSelection | null {
		const raw = hash.replace(/^#/, '').replace(/^\?/, '');

		if (!raw) {
			return null;
		}

		const params = new URLSearchParams(raw);
		const projectId = params.get('project') || params.get('p') || '';
		const serviceId = params.get('service') || params.get('container') || params.get('c') || '';

		if (!projectId) {
			return null;
		}

		return { projectId, serviceId };
	}

	function selectionHash(projectId: string, serviceId: string) {
		const params = new URLSearchParams();
		params.set('project', projectId);

		if (serviceId) {
			params.set('service', serviceId);
		}

		return `#${params.toString()}`;
	}

	function writeSelectionHash(projectId: string, serviceId: string) {
		if (!browser || !projectId) {
			return;
		}

		const hash = selectionHash(projectId, serviceId);

		if (window.location.hash === hash) {
			return;
		}

		window.history.replaceState(null, '', `${window.location.pathname}${window.location.search}${hash}`);
	}

	$effect(() => {
		if (!visibleProjects.length) {
			if (selectedProjectId) {
				selectProject('');
			}

			return;
		}

		const exists = visibleProjects.some((project) => project.id === selectedProjectId);
		const hashProjectExists = pendingHashSelection?.projectId
			? visibleProjects.some((project) => project.id === pendingHashSelection?.projectId)
			: false;

		if (hashProjectExists) {
			return;
		}

		if (!selectedProjectId || !exists) {
			selectProject(visibleProjects[0].id);
		}
	});

	$effect(() => {
		const target = pendingHashSelection;

		if (!target) {
			return;
		}

		const project = visibleProjects.find((entry) => entry.id === target.projectId);

		if (!project) {
			return;
		}

		if (selectedProjectId !== target.projectId) {
			selectProject(target.projectId);
			return;
		}

		if (!target.serviceId) {
			pendingHashSelection = null;
			return;
		}

		if (!selectedProjectServicesQuery.isReady) {
			return;
		}

		const service = selectedServices.find((entry) => entry.id === target.serviceId);

		if (service) {
			setProjectExpanded(target.projectId, true);

			if (selectedContainerId !== target.serviceId) {
				selectContainer(target.projectId, target.serviceId);
				return;
			}
		}

		pendingHashSelection = null;
	});

	$effect(() => {
		if (diskPageOpen || pendingHashSelection || !selectedProjectId) {
			return;
		}

		writeSelectionHash(selectedProjectId, selectedContainerId);
	});

	$effect(() => {
		if (!selectedContainerId) {
			return;
		}

		if (!selectedProjectServicesQuery.isReady) {
			return;
		}

		if (!selectedContainer || selectedContainer.projectId !== selectedProjectId) {
			updateUiState({ selectedContainerId: '' });
		}
	});

	function toggleAutoRefresh() {
		updateUiState({ autoRefreshPaused: !autoRefreshPaused });
	}

	function handleManualRefresh() {
		void refresh({ silent: true });
	}

	async function openSearch(event?: MouseEvent) {
		if (searchOpen) {
			event?.preventDefault();
			searchInput?.focus();
			return;
		}

		event?.preventDefault();
		searchExpanded = true;
		await tick();
		searchInput?.focus();
	}

	function collapseSearch() {
		if (!hasFilter) {
			searchExpanded = false;
		}
	}

	function clampSidebarWidth(width: number) {
		const viewportMax =
			typeof window === 'undefined'
				? MAX_SIDEBAR_WIDTH
				: Math.max(MIN_SIDEBAR_WIDTH, Math.min(MAX_SIDEBAR_WIDTH, window.innerWidth - MIN_PANEL_WIDTH));

		return Math.max(MIN_SIDEBAR_WIDTH, Math.min(viewportMax, Math.round(width)));
	}

	function startSidebarResize(event: MouseEvent) {
		if (!isPrimaryMouse(event) || typeof window === 'undefined' || window.innerWidth <= 700) {
			return;
		}

		event.preventDefault();
		contextMenu = null;

		const initialWidth = sidebarWidth;
		dragSidebarWidth = initialWidth;
		document.body.style.cursor = 'col-resize';
		document.body.style.userSelect = 'none';

		const handleMove = (moveEvent: MouseEvent) => {
			dragSidebarWidth = clampSidebarWidth(moveEvent.clientX);
		};

		const handleUp = () => {
			window.removeEventListener('mousemove', handleMove);
			window.removeEventListener('mouseup', handleUp);
			document.body.style.cursor = '';
			document.body.style.userSelect = '';

			const settledWidth = clampSidebarWidth(dragSidebarWidth ?? initialWidth);
			dragSidebarWidth = null;
			setSidebarWidth(settledWidth);
		};

		window.addEventListener('mousemove', handleMove);
		window.addEventListener('mouseup', handleUp, { once: true });
	}

	function formatBuildTime(value: string | null) {
		if (!value) {
			return '';
		}

		const date = new Date(value);

		if (Number.isNaN(date.getTime())) {
			return '';
		}

		return new Intl.DateTimeFormat('en-GB', {
			hour: '2-digit',
			minute: '2-digit'
		}).format(date);
	}

	function buildStateChipClass(build: ComposeBuild) {
		if (build.status === 'running') {
			return 'state-chip-running';
		}

		return build.status === 'succeeded' ? 'state-chip-running' : 'state-chip-exited';
	}

	function buildStatusLabel(build: ComposeBuild) {
		if (build.status === 'running') {
			return 'building';
		}

		if (build.kind === 'watch' && build.status === 'succeeded') {
			return 'watching';
		}

		return build.status === 'succeeded' ? 'succeeded' : 'failed';
	}

	function buildRowTitle(build: ComposeBuild) {
		return buildTitle(build);
	}

	function buildPanelOpen(buildId: string) {
		const currentBuild = selectedProjectBuilds[0];
		return (
			buildPanels[buildId] ??
			(currentBuild?.id === buildId &&
				(currentBuild.status === 'failed' ||
					Boolean(buildStreamErrors[buildId]) ||
					buildStreamEntriesForBuild(buildId).some((entry) =>
						isErrorLogLine(entry.stream, entry.message)
					)))
		);
	}

	function toggleBuildPanel(buildId: string) {
		buildPanels = {
			...buildPanels,
			[buildId]: !buildPanelOpen(buildId)
		};
	}

	function toggleBuildErrors(buildId: string) {
		buildErrorFilters[buildId] = !buildErrorFilters[buildId];
		buildPanels[buildId] = true;
	}

	function buildStreamEntriesForBuild(buildId: string) {
		return buildStreamEntries.filter((entry) => entry.buildId === buildId);
	}

	function serviceLogKey(projectId: string, serviceId: string) {
		return `${projectId}:${serviceId}`;
	}

	function serviceLogsFor(project: ComposeProject, service: ComposeService) {
		return serviceLogEntries[serviceLogKey(project.id, service.id)] ?? [];
	}

	function serviceLogOpen(project: ComposeProject, service: ComposeService) {
		return serviceLogPanels[serviceLogKey(project.id, service.id)] ?? false;
	}

	function serviceLogErrorCount(project: ComposeProject, service: ComposeService) {
		return serviceLogsFor(project, service).filter((entry) => entry.isError).length;
	}

	function toggleServiceLogErrors(project: ComposeProject, service: ComposeService) {
		const key = serviceLogKey(project.id, service.id);
		serviceLogErrorFilters[key] = !serviceLogErrorFilters[key];
		if (!serviceLogOpen(project, service)) toggleServiceLogs(project, service);
	}

	function clearServiceLogs(project: ComposeProject, service: ComposeService) {
		serviceLogEntries = {
			...serviceLogEntries,
			[serviceLogKey(project.id, service.id)]: []
		};
	}

	function clearActiveServiceLogs() {
		if (!selectedProject) {
			return;
		}

		const openSelectedService =
			selectedContainer && serviceLogOpen(selectedProject, selectedContainer) ? selectedContainer : undefined;
		const openService =
			openSelectedService ?? selectedServices.find((service) => serviceLogOpen(selectedProject, service));

		if (openService) {
			clearServiceLogs(selectedProject, openService);
		}
	}

	function handleGlobalKeydown(event: KeyboardEvent) {
		if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'k') {
			event.preventDefault();
			clearActiveServiceLogs();
		}
	}

	function processPanelOpen(entryId: string) {
		return processPanels[entryId] ?? false;
	}

	function toggleProcessPanel(entryId: string) {
		processPanels = {
			...processPanels,
			[entryId]: !processPanelOpen(entryId)
		};
	}

	function splitComposePath(path: string | undefined) {
		if (!path) {
			return [];
		}

		return [...new Set(path.split(',').map((entry) => entry.trim()).filter(Boolean))];
	}

	function composeFilePaths(project: ComposeProject | undefined) {
		return splitComposePath(project?.path);
	}

	function actionComposePath(project: ComposeProject, service?: ComposeService) {
		return composeActionPath(project, service);
	}

	function actionTarget(project: ComposeProject, path: string) {
		return { id: project.id, path };
	}

	function composeFileKey(projectId: string, filePath: string) {
		return `${projectId}:${filePath}`;
	}

	function composeFileName(filePath: string) {
		const parts = filePath.split('/').filter(Boolean);
		return parts.at(-1) ?? filePath;
	}

	function composePanelState(projectId: string, filePath: string): ConfigPanelState {
		return (
			configPanels[composeFileKey(projectId, filePath)] ?? {
				open: false,
				loading: false,
				error: '',
				content: ''
			}
		);
	}

	async function toggleComposeConfig(project: ComposeProject, filePath: string) {
		if (!uiState) {
			return;
		}

		const key = composeFileKey(project.id, filePath);
		const current = composePanelState(project.id, filePath);

		if (current.open) {
			configPanels = {
				...configPanels,
				[key]: {
					...current,
					open: false
				}
			};
			return;
		}

		configPanels = {
			...configPanels,
			[key]: {
				...current,
				open: true,
				loading: !current.content && !current.error
			}
		};

		if (current.content || current.error) {
			return;
		}

		try {
			const content = await loadProjectConfig(uiState, project.id, filePath, 'yaml');
			configPanels = {
				...configPanels,
				[key]: {
					open: true,
					loading: false,
					error: '',
					content
				}
			};
		} catch (error) {
			configPanels = {
				...configPanels,
				[key]: {
					open: true,
					loading: false,
					error: errorMessage(error, `Failed to load config for ${composeFileName(filePath)}.`),
					content: ''
				}
			};
		}
	}

	function projectStartButtonSpinning(project: ComposeProject) {
		return Boolean(projectPendingStatusLabel(project));
	}

	function projectRestarting(project: ComposeProject) {
		return isProjectRestarting(project, sidebarServices, activeActions);
	}

	function projectPendingStatusLabel(project: ComposeProject) {
		return projectPendingStatus(project, sidebarServices, builds, activeActions);
	}

	// Compose lists a project whose files fail to load with status "error". When
	// another variant loads or runs, the error accompanies its normal status.
	function projectConfigBroken(project: ComposeProject | undefined) {
		return Boolean(project?.configError) && project?.statusLabel.trim().toLowerCase() === 'error';
	}

	function projectDisplayStatusLabel(project: ComposeProject | undefined) {
		if (!project) {
			return 'Unknown';
		}

		return (
			projectPendingStatusLabel(project) ||
			(latestBuildFailure(builds, project)
				? 'Build failed'
				: projectConfigBroken(project)
					? 'Config error'
					: project.statusLabel) ||
			'Unknown'
		);
	}

	function projectDisplayChipClass(project: ComposeProject | undefined) {
		if (!project) {
			return '';
		}

		if (isProjectRestarting(project, sidebarServices)) {
			return 'state-chip-exited';
		}

		return projectPendingStatusLabel(project)
			? 'warn-state'
			: latestBuildFailure(builds, project) || projectConfigBroken(project)
				? 'state-chip-exited'
				: projectStateChipClass(project);
	}

	function serviceStartButtonSpinning(project: ComposeProject, service: ComposeService) {
		return Boolean(servicePendingStatusLabel(project, service));
	}

	function servicePendingStatusLabel(project: ComposeProject | undefined, service: ComposeService) {
		return project ? servicePendingStatus(service, builds, activeActions) : '';
	}

	function serviceDisplayStateLabel(project: ComposeProject | undefined, service: ComposeService) {
		return (
			servicePendingStatusLabel(project, service) ||
			(project && latestBuildFailure(builds, project, service) ? 'build failed' : service.state)
		);
	}

	function serviceDisplayStatusText(project: ComposeProject | undefined, service: ComposeService) {
		return (
			servicePendingStatusLabel(project, service) ||
			(project && latestBuildFailure(builds, project, service)
				? 'Build failed — see build output'
				: service.stateText)
		);
	}

	function serviceDisplayChipClass(project: ComposeProject | undefined, service: ComposeService) {
		if (isServiceRestarting(service)) {
			return 'state-chip-exited';
		}

		return servicePendingStatusLabel(project, service)
			? 'state-chip-mixed'
			: project && latestBuildFailure(builds, project, service)
				? 'state-chip-exited'
				: serviceStateChipClass(service);
	}

	function currentBuilds() {
		return [...buildsCollection.state.values()] as ComposeBuild[];
	}

	function upsertLocalBuild(build: ComposeBuild) {
		hydrateBuilds([...currentBuilds().filter((entry) => entry.id !== build.id), build]);
	}

	function currentWatchBuild(projectId: string) {
		const buildId = watchBuildIds.get(projectId);
		return buildId ? currentBuilds().find((build) => build.id === buildId) : undefined;
	}

	function resolveBuildCompletionWaiters(buildId: string, status: 'succeeded' | 'failed') {
		const waiters = buildCompletionWaiters.get(buildId);
		if (!waiters) return;
		buildCompletionWaiters.delete(buildId);
		for (const resolve of waiters) {
			resolve(status);
		}
	}

	function waitForBuildCompletion(buildId: string): Promise<'succeeded' | 'failed'> {
		const existing = currentBuilds().find((entry) => entry.id === buildId);
		if (existing && existing.status !== 'running') {
			return Promise.resolve(existing.status === 'failed' ? 'failed' : 'succeeded');
		}
		return new Promise((resolve) => {
			let waiters = buildCompletionWaiters.get(buildId);
			if (!waiters) {
				waiters = new Set();
				buildCompletionWaiters.set(buildId, waiters);
			}
			waiters.add(resolve);
		});
	}

	function setBuildStatus(buildId: string, status: 'running' | 'succeeded' | 'failed') {
		const nextBuilds = currentBuilds().map((build) =>
			build.id === buildId
				? {
						...build,
						status,
						finishedAt: status === 'running' ? null : new Date().toISOString(),
						success: status === 'running' ? null : status === 'succeeded'
					}
				: build
		);

		hydrateBuilds(nextBuilds);
		if (status !== 'running') {
			resolveBuildCompletionWaiters(buildId, status);
		}
	}

	function ensureWatchBuild(project: Pick<ComposeProject, 'id' | 'name'>, service?: ComposeService) {
		const existing = currentWatchBuild(project.id);
		if (existing) {
			const nextBuild = {
				...existing,
				status: 'running' as const,
				finishedAt: null,
				success: null,
				targetName: service?.serviceName ?? existing.targetName ?? project.name
			};
			upsertLocalBuild(nextBuild);
			return nextBuild;
		}

		const build: ComposeBuild = {
			id: `watch-${project.id}-${Date.now()}-${crypto.randomUUID()}`,
			projectId: project.id,
			projectName: project.name,
			kind: 'watch',
			serviceName: service?.serviceName,
			targetName: service?.serviceName ?? project.name,
			status: 'running',
			startedAt: new Date().toISOString(),
			finishedAt: null,
			success: null,
			streamUrl: ''
		};

		upsertLocalBuild(build);
		watchBuildIds.set(project.id, build.id);

		return build;
	}

	function appendBuildStreamEntry(
		buildId: string,
		projectId: string,
		payload: {
			stream?: string;
			source?: string;
			message?: string;
			time?: string;
		},
		fallbackSource: string
	) {
		const message = String(payload.message ?? '');

		if (!message.trim()) {
			return;
		}

		buildStreamEntries = [
			...buildStreamEntries,
			{
				id: `${buildId}-${Date.now()}-${crypto.randomUUID()}`,
				buildId,
				projectId,
				time: formatBuildTime(String(payload.time ?? '')) || formatBuildTime(new Date().toISOString()),
				source: String(payload.source ?? '').trim() || fallbackSource,
				stream: String(payload.stream ?? ''),
				message
			}
		];
	}

	function isErrorLogLine(stream: string, message: string) {
		return stream.toLowerCase() === 'stderr' || /\b(error|failed|exception|panic|fatal)\b/i.test(message);
	}

	function parseExecCompletionMessage(message: string) {
		const match = /^exec\s+([a-f0-9]+)\s+exited with code\s+(-?\d+)$/i.exec(message.trim());

		if (!match) {
			return null;
		}

		return {
			execId: match[1],
			code: Number(match[2])
		};
	}

	function parseExecStartMessage(message: string) {
		const match = /^exec\s+([a-f0-9]+)\s+started(?::.*)?$/i.exec(message.trim());
		return match ? { execId: match[1] } : null;
	}

	function appendServiceLogEntry(project: ComposeProject, service: ComposeService, entry: Omit<ServiceLogEntry, 'id' | 'projectId' | 'serviceId'>) {
		const key = serviceLogKey(project.id, service.id);
		const id = `${key}-${Date.now()}-${crypto.randomUUID()}`;

		serviceLogEntries = {
			...serviceLogEntries,
			[key]: [
				...(serviceLogEntries[key] ?? []),
				{
					...entry,
					id,
					projectId: project.id,
					serviceId: service.id
				}
			].slice(-500)
		};

		return id;
	}

	function latestRunningCommandEntryId(project: ComposeProject, service: ComposeService) {
		const key = serviceLogKey(project.id, service.id);
		const entries = serviceLogEntries[key] ?? [];

		for (let index = entries.length - 1; index >= 0; index -= 1) {
			const entry = entries[index];

			if (entry.isCommand && entry.commandStatus === 'running') {
				return entry.id;
			}
		}

		return '';
	}

	function markServiceCommandEntry(
		project: ComposeProject,
		service: ComposeService,
		status: 'running' | 'succeeded' | 'failed',
		options: { entryId?: string; execId?: string } = {}
	) {
		const key = serviceLogKey(project.id, service.id);
		const entries = serviceLogEntries[key] ?? [];
		let targetIndex = -1;

		for (let index = entries.length - 1; index >= 0; index -= 1) {
			const entry = entries[index];

			if (
				(options.entryId && entry.id === options.entryId) ||
				(options.execId && entry.execId === options.execId) ||
				(!options.entryId && !options.execId && entry.isCommand && entry.commandStatus === 'running')
			) {
				targetIndex = index;
				break;
			}
		}

		if (targetIndex < 0) {
			return false;
		}

		serviceLogEntries = {
			...serviceLogEntries,
			[key]: entries.map((entry, index) =>
				index === targetIndex
					? {
							...entry,
							commandStatus: status,
							execId: options.execId ?? entry.execId,
							isError: status === 'failed' || entry.isError
						}
					: entry
			)
		};

		return true;
	}

	function trackExecCommand(project: ComposeProject, service: ComposeService, execId: string, entryId = latestRunningCommandEntryId(project, service)) {
		if (!entryId) {
			return false;
		}

		execCommandLogEntries.set(execId, {
			key: serviceLogKey(project.id, service.id),
			entryId
		});
		return markServiceCommandEntry(project, service, 'running', { entryId, execId });
	}

	function closeServiceLogStream(key: string) {
		const source = serviceLogEventSources.get(key);

		if (source) {
			source.close();
			serviceLogEventSources.delete(key);
		}
	}

	function subscribeToServiceLogs(project: ComposeProject, service: ComposeService) {
		if (!uiState) {
			return;
		}

		const key = serviceLogKey(project.id, service.id);

		if (!serviceCanStreamLogs(service, currentBuilds(), activeActions)) {
			closeServiceLogStream(key);
			if (serviceLogStreamErrors[key]) {
				serviceLogStreamErrors = { ...serviceLogStreamErrors, [key]: '' };
			}
			return;
		}

		if (serviceLogEventSources.has(key)) {
			return;
		}

		const concretePath = actionComposePath(project, service) || service.composePath || project.path;
		const streamUrl = composeLogsStreamUrl(uiState, project.name || project.id, {
			path: concretePath,
			services: [service.serviceName],
			follow: true,
			tail: '200'
		});
		const source = new EventSource(streamUrl);
		serviceLogEventSources.set(key, source);

		source.addEventListener('message', (event) => {
			try {
				const payload = parseOutputMessage((event as MessageEvent).data);
				const message = String(payload.message ?? '');

				if (!message) {
					return;
				}

				const execStart = parseExecStartMessage(message);

				if (execStart) {
					trackExecCommand(project, service, execStart.execId);
					return;
				}

				const execCompletion = parseExecCompletionMessage(message);

				if (execCompletion) {
					const status = execCompletion.code === 0 ? 'succeeded' : 'failed';
					const trackedEntry = execCommandLogEntries.get(execCompletion.execId);

					if (trackedEntry) {
						markServiceCommandEntry(project, service, status, {
							entryId: trackedEntry.entryId,
							execId: execCompletion.execId
						});
					} else if (trackExecCommand(project, service, execCompletion.execId)) {
						markServiceCommandEntry(project, service, status, {
							execId: execCompletion.execId
						});
					} else {
						pendingExecCompletions.set(execCompletion.execId, execCompletion.code);
					}

					return;
				}

				const stream = String(payload.stream ?? '').trim();
				appendServiceLogEntry(project, service, {
					time: formatBuildTime(String(payload.time ?? '')) || formatBuildTime(new Date().toISOString()),
					source: String(payload.source ?? '').trim() || service.containerName || service.serviceName,
					stream,
					message,
					isError: isErrorLogLine(stream, message)
				});
			} catch {
				// Ignore malformed log messages.
			}
		});

		source.onopen = () => {
			serviceLogStreamErrors = { ...serviceLogStreamErrors, [key]: '' };
		};
		source.onerror = () => {
			const latestService =
				sidebarServices.find((entry) => entry.id === service.id) ?? service;
			const liveBuilds = currentBuilds();
			if (
				!serviceCanStreamLogs(latestService, liveBuilds, activeActions) ||
				Boolean(servicePendingStatus(latestService, liveBuilds, activeActions))
			) {
				closeServiceLogStream(key);
				serviceLogStreamErrors = { ...serviceLogStreamErrors, [key]: '' };
				return;
			}
			serviceLogStreamErrors = {
				...serviceLogStreamErrors,
				[key]: 'Log stream disconnected. Reconnecting…'
			};
		};
	}

	function toggleServiceLogs(project: ComposeProject, service: ComposeService) {
		const key = serviceLogKey(project.id, service.id);
		const nextOpen = !serviceLogOpen(project, service);

		serviceLogPanels = {
			...serviceLogPanels,
			[key]: nextOpen
		};

		if (nextOpen) {
			subscribeToServiceLogs(project, service);
		} else {
			closeServiceLogStream(key);
		}
	}

	function serviceCommandValue(project: ComposeProject, service: ComposeService) {
		return serviceCommandInputs[serviceLogKey(project.id, service.id)] ?? '';
	}

	function setServiceCommandValue(project: ComposeProject, service: ComposeService, value: string) {
		serviceCommandInputs = {
			...serviceCommandInputs,
			[serviceLogKey(project.id, service.id)]: value
		};
	}

	async function runServiceCommand(project: ComposeProject, service: ComposeService) {
		if (!uiState) {
			return;
		}

		const key = serviceLogKey(project.id, service.id);
		const shell = serviceCommandValue(project, service).trim();

		if (!shell || serviceCommandBusy[key]) {
			return;
		}

		serviceCommandBusy = { ...serviceCommandBusy, [key]: true };
		subscribeToServiceLogs(project, service);
		const commandLogId = appendServiceLogEntry(project, service, {
			time: formatBuildTime(new Date().toISOString()),
			source: 'exec',
			stream: 'command',
			message: `$ ${shell}`,
			isError: false,
			isCommand: true,
			commandStatus: 'running'
		});

		try {
			const result = await executeProjectCommand(uiState, project, {
				path: actionComposePath(project, service) || service.composePath || project.path,
				service: service.serviceName,
				container: service.containerName,
				shell,
				shellExecutable: '/bin/bash',
				startStopped: true,
				tty: false
			});
			const execId = typeof result.execId === 'string' ? result.execId : '';

			if (execId) {
				trackExecCommand(project, service, execId, commandLogId);

				const completionCode = pendingExecCompletions.get(execId);

				if (typeof completionCode === 'number') {
					markServiceCommandEntry(project, service, completionCode === 0 ? 'succeeded' : 'failed', {
						entryId: commandLogId,
						execId
					});
					pendingExecCompletions.delete(execId);
				}
			}

			setServiceCommandValue(project, service, '');
		} catch (error) {
			const message = errorMessage(error, `Failed to execute command in ${service.serviceName}.`);
			markServiceCommandEntry(project, service, 'failed', { entryId: commandLogId });
			reportActionError(project, 'Command failed', message);
		} finally {
			serviceCommandBusy = { ...serviceCommandBusy, [key]: false };
		}
	}

	function setWatchBuildStatus(
		projectId: string,
		status: 'running' | 'succeeded' | 'failed',
		options?: { clear?: boolean }
	) {
		const buildId = watchBuildIds.get(projectId);

		if (!buildId) {
			return;
		}
		setBuildStatus(buildId, status);

		if (options?.clear) {
			watchBuildIds.delete(projectId);
		}
	}

	function projectWatchActive(project: ComposeProject, service?: ComposeService) {
		if (service) {
			return isServiceIndependentlyWatched(project, service.serviceName);
		}
		return isProjectWatchActive(project);
	}

	function watchMessageStartsProgress(message: string) {
		return /rebuilding service|building service|refreshing services/i.test(message);
	}

	function watchMessageFinishesProgress(message: string) {
		return /service\(s\).*successfully built|has been recreated|ready\s+in\s+\d+|watch disabled|syncing service|hmr update/i.test(message);
	}

	function messageFailsProgress(message: string) {
		return /\berror\b|failed|exited with code [1-9]\d*/i.test(message);
	}

	function registerStartedBuild(
		project: ComposeProject,
		startResult: { buildId?: string; buildUrl?: string; watching?: boolean; watchUrl?: string },
		service?: ComposeService
	) {
		let build: ComposeBuild | null = null;

		if (startResult.buildId) {
			build = {
				id: startResult.buildId,
				projectId: project.id,
				projectName: project.name,
				kind: 'build',
				serviceName: service?.serviceName,
				targetName: service?.serviceName ?? project.name,
				status: 'running',
				startedAt: new Date().toISOString(),
				finishedAt: null,
				success: null,
				streamUrl:
					startResult.buildUrl || `/builds/${encodeURIComponent(startResult.buildId)}/stream`
			};

			const existing = currentBuilds().find((entry) => entry.id === build?.id);
			if (existing)
				build = {
					...build,
					serviceNames: existing.serviceNames,
					serviceName: existing.serviceName ?? build.serviceName,
					targetName: existing.targetName ?? build.targetName,
					startedAt: existing.startedAt,
					serverStartedAt: existing.serverStartedAt,
					status: existing.status,
					success: existing.success,
					finishedAt: existing.finishedAt
				};
			upsertLocalBuild(build);
			syncBuildStreams(currentBuilds());
		}

		if (startResult.watching || startResult.watchUrl) {
			const watchBuildId = ensureWatchBuild(project, service).id;
			subscribeToWatch(project, watchBuildId, true);
		}
	}

	async function refreshBuildState() {
		if (!uiState || refreshingBuilds || disposed) return currentBuilds();
		refreshingBuilds = true;
		try {
			const incoming = await loadBuilds(uiState);
			if (disposed) return currentBuilds();
			for (const build of incoming) {
				if (isReplacementBuild(currentBuilds().find((entry) => entry.id === build.id), build)) {
					buildStreamControllers.get(build.id)?.abort();
					buildStreamControllers.delete(build.id);
					capturedBuilds.delete(build.id);
					buildStreamEntries = buildStreamEntries.filter((entry) => entry.buildId !== build.id);
					resolveBuildCompletionWaiters(build.id, 'failed');
				}
			}
			const nextBuilds = mergeBuilds(currentBuilds(), incoming);
			hydrateBuilds(nextBuilds);
			buildHistoryError = '';
			for (const build of nextBuilds) {
				if (build.status !== 'running') {
					resolveBuildCompletionWaiters(build.id, build.status === 'failed' ? 'failed' : 'succeeded');
				}
			}
			syncBuildStreams(nextBuilds);
			return nextBuilds;
		} catch (error) {
			buildHistoryError = errorMessage(error, 'Build history is unavailable. Retrying…');
			return currentBuilds();
		} finally {
			refreshingBuilds = false;
		}
	}

	function buildEntryFromMessage(
		buildId: string,
		projectId: string,
		message: OutputMessage,
		index: number
	): BuildStreamEntry {
		return {
			id: `${buildId}:${index}`,
			buildId,
			projectId,
			time: formatBuildTime(message.time ?? ''),
			source: message.source || 'Compose',
			stream: message.stream || '',
			message: message.message
		};
	}

	function replaceBuildStreamOutput(buildId: string, projectId: string, messages: OutputMessage[]) {
		buildStreamEntries = [
			...buildStreamEntries.filter((entry) => entry.buildId !== buildId),
			...messages.map((message, index) => buildEntryFromMessage(buildId, projectId, message, index))
		];
	}

	function buildMatchesSelectedProject(build: ComposeBuild) {
		return Boolean(
			selectedProject &&
				(build.projectId === selectedProject.id || build.projectName === selectedProject.name)
		);
	}

	function closeAllBuildsStream() {
		if (allBuildsStreamReconnectTimer !== null) {
			window.clearTimeout(allBuildsStreamReconnectTimer);
			allBuildsStreamReconnectTimer = null;
		}
		if (allBuildsStreamController) {
			allBuildsStreamController.abort();
			allBuildsStreamController = null;
		}
	}

	function ensureAllBuildsStream() {
		if (!uiState || disposed || !allBuildsStreamSupported || allBuildsStreamController) return;
		if (allBuildsStreamReconnectTimer !== null) {
			window.clearTimeout(allBuildsStreamReconnectTimer);
			allBuildsStreamReconnectTimer = null;
		}
		const controller = new AbortController();
		allBuildsStreamController = controller;
		const streamUrl = allBuildsStreamUrl(uiState);
		const seenPerBuild = new Map<string, number>();

		for (const build of currentBuilds()) {
			if (build.status === 'running' && buildStreamErrors[build.id]) {
				buildStreamErrors = { ...buildStreamErrors, [build.id]: '' };
			}
		}

		void (async () => {
			try {
				await readMultiplexedBuildStream(streamUrl, controller.signal, (message) => {
					const buildId = message.buildId?.trim();
					if (!buildId) return;
					if (buildStreamErrors[buildId]) {
						buildStreamErrors = { ...buildStreamErrors, [buildId]: '' };
					}
					const index = seenPerBuild.get(buildId) ?? 0;
					seenPerBuild.set(buildId, index + 1);
					const build = currentBuilds().find((entry) => entry.id === buildId);
					const projectId = build?.projectId || message.project || '';
					const existingCount = buildStreamEntriesForBuild(buildId).length;
					if (index >= existingCount) {
						buildStreamEntries.push(buildEntryFromMessage(buildId, projectId, message, index));
					}
					const status = buildCompletion(message);
					if (status) {
						setBuildStatus(buildId, status);
						capturedBuilds.delete(buildId);
						void refreshBuildState();
						syncBuildStreams(currentBuilds());
					}
				});
			} catch (error) {
				if (controller.signal.aborted || disposed) return;
				if (error instanceof StreamHttpError && error.status === 404) {
					allBuildsStreamSupported = false;
					syncBuildStreams(currentBuilds());
					return;
				}
				const hasRunning = currentBuilds().some(
					(entry) => entry.kind !== 'watch' && entry.streamUrl && entry.status === 'running'
				);
				if (hasRunning && allBuildsStreamReconnectTimer === null) {
					allBuildsStreamReconnectTimer = window.setTimeout(() => {
						allBuildsStreamReconnectTimer = null;
						syncBuildStreams(currentBuilds());
					}, 1500);
				}
			} finally {
				if (allBuildsStreamController === controller) {
					allBuildsStreamController = null;
				}
			}
		})();
	}

	function pumpCompletedBuildQueue() {
		if (!uiState || disposed || completedBuildSyncActive) return;
		const candidates = currentBuilds()
			.filter(
				(entry) =>
					entry.kind !== 'watch' &&
					Boolean(entry.streamUrl) &&
					entry.status !== 'running' &&
					!capturedBuilds.has(entry.id) &&
					!buildStreamControllers.has(entry.id)
			)
			.sort((left, right) => {
				const selectedDiff =
					Number(buildMatchesSelectedProject(right)) - Number(buildMatchesSelectedProject(left));
				if (selectedDiff !== 0) return selectedDiff;
				const failedDiff =
					Number(right.status === 'failed') - Number(left.status === 'failed');
				if (failedDiff !== 0) return failedDiff;
				return (Date.parse(right.startedAt || '') || 0) - (Date.parse(left.startedAt || '') || 0);
			});

		const next = candidates[0];
		if (!next || !next.streamUrl) return;

		completedBuildSyncActive = true;
		const controller = new AbortController();
		completedBuildSyncController = controller;
		const streamUrl = resolveBuildStreamUrl(uiState, next.streamUrl);

		void (async () => {
			let shouldContinue = false;
			try {
				const messages = await readBuildOutput(streamUrl, controller.signal, () => {});
				if (controller.signal.aborted || disposed) return;
				replaceBuildStreamOutput(next.id, next.projectId, messages);
				if (buildStreamErrors[next.id]) {
					buildStreamErrors = { ...buildStreamErrors, [next.id]: '' };
				}
				capturedBuilds.add(next.id);
				shouldContinue = true;
			} catch (error) {
				if (!controller.signal.aborted && !disposed) {
					if (error instanceof StreamHttpError && error.status === 404) {
						capturedBuilds.add(next.id);
						shouldContinue = true;
					} else {
						buildStreamErrors = {
							...buildStreamErrors,
							[next.id]: errorMessage(error, 'Build output is unavailable. Retrying…')
						};
					}
				}
			} finally {
				if (completedBuildSyncController === controller) {
					completedBuildSyncController = null;
				}
				completedBuildSyncActive = false;
				if (shouldContinue && !disposed) {
					pumpCompletedBuildQueue();
				}
			}
		})();
	}

	function syncBuildStreams(list: ComposeBuild[] = currentBuilds()) {
		if (!uiState || disposed) return;
		const runningBuilds = list
			.filter((entry) => entry.kind !== 'watch' && Boolean(entry.streamUrl) && entry.status === 'running')
			.sort((left, right) => {
				const selectedDiff =
					Number(buildMatchesSelectedProject(right)) - Number(buildMatchesSelectedProject(left));
				if (selectedDiff !== 0) return selectedDiff;
				return (Date.parse(right.startedAt || '') || 0) - (Date.parse(left.startedAt || '') || 0);
			});

		if (runningBuilds.length > 0) {
			if (allBuildsStreamSupported) {
				ensureAllBuildsStream();
			} else {
				for (const build of runningBuilds) {
					if (buildStreamControllers.size >= MAX_FALLBACK_LIVE_BUILD_STREAMS) break;
					subscribeToBuild(build);
				}
			}
		} else {
			closeAllBuildsStream();
		}

		pumpCompletedBuildQueue();
	}

	function retryBuildOutput(build: ComposeBuild) {
		buildStreamErrors = { ...buildStreamErrors, [build.id]: '' };
		if (build.status === 'running' && allBuildsStreamSupported) {
			closeAllBuildsStream();
			ensureAllBuildsStream();
			return;
		}
		capturedBuilds.delete(build.id);
		subscribeToBuild(build);
	}

	function subscribeToBuild(build: ComposeBuild) {
		if (!uiState || disposed || !build.streamUrl || buildStreamControllers.has(build.id)) return;
		const controller = new AbortController();
		buildStreamControllers.set(build.id, controller);
		buildStreamErrors = { ...buildStreamErrors, [build.id]: '' };
		const streamUrl = resolveBuildStreamUrl(uiState, build.streamUrl);
		const capturedLength = buildStreamEntriesForBuild(build.id).length;
		void (async () => {
			const attempt: OutputMessage[] = [];
			try {
				let messages = await readBuildOutput(streamUrl, controller.signal, (message) => {
					attempt.push(message);
					// Keep previously captured output visible until replay has caught up.
					if (attempt.length > capturedLength) {
						buildStreamEntries.push(
							buildEntryFromMessage(build.id, build.projectId, message, attempt.length - 1)
						);
					}
					const status = buildCompletion(message);
					if (status) setBuildStatus(build.id, status);
				});
				if (build.status === 'running') {
					// The server can drop live messages for slow subscribers. Once finished,
					// replay its complete stored backlog to recover every retained line.
					messages = await readBuildOutput(streamUrl, controller.signal, () => {});
				}
				if (controller.signal.aborted) return;
				replaceBuildStreamOutput(build.id, build.projectId, messages);
				capturedBuilds.add(build.id);
				void refreshBuildState();
			} catch (error) {
				if (!controller.signal.aborted) {
					buildStreamErrors = {
						...buildStreamErrors,
						[build.id]: errorMessage(error, 'Build output is unavailable. Retrying…')
					};
				}
			} finally {
				if (buildStreamControllers.get(build.id) === controller) buildStreamControllers.delete(build.id);
			}
		})();
	}

	function watchScopeKey(project: Pick<ComposeProject, 'watches'>) {
		return project.watches
			.map((scope) => (scope.services?.length ? [...scope.services].sort().join('+') : '*'))
			.sort()
			.join('|');
	}

	function closeWatchStream(projectId: string, options?: { keepBuild?: boolean }) {
		const entry = watchEventSources.get(projectId);

		if (entry) {
			entry.source.close();
			watchEventSources.delete(projectId);
		}

		if (!options?.keepBuild) {
			setWatchBuildStatus(
				projectId,
				currentWatchBuild(projectId)?.status === 'failed' ? 'failed' : 'succeeded',
				{ clear: true }
			);
		}
	}

	function subscribeToWatch(
		project: Pick<ComposeProject, 'id' | 'name' | 'watchingServices' | 'watches'>,
		buildId?: string,
		forceReconnect = false
	) {
		if (!uiState) {
			return;
		}
		const scopeKey = watchScopeKey(project);
		const existing = watchEventSources.get(project.id);
		if (existing) {
			if (!forceReconnect && existing.scopeKey === scopeKey) {
				return;
			}
			closeWatchStream(project.id, { keepBuild: true });
		}

		const streamUrl = resolveBuildStreamUrl(
			uiState,
			`/watch/${encodeURIComponent(project.name || project.id)}`
		);

		if (!streamUrl) {
			return;
		}

		const source = new EventSource(streamUrl);
		watchEventSources.set(project.id, { source, scopeKey });
		const watchBuildId = buildId ?? ensureWatchBuild(project).id;

		if (!buildId) {
			setWatchBuildStatus(project.id, 'succeeded');
		}

		source.addEventListener('message', (event) => {
			try {
				const payload = parseOutputMessage((event as MessageEvent).data);
				const payloadProject = String(payload.project ?? '').trim();
				const projectId = !payloadProject || payloadProject === project.name ? project.id : payloadProject;
				const message = String(payload.message ?? '');

				if (!message) {
					return;
				}

				appendBuildStreamEntry(watchBuildId, projectId, payload, 'Watch');

				if (watchMessageStartsProgress(message)) {
					setWatchBuildStatus(project.id, 'running');
				}

				if (messageFailsProgress(message)) {
					setWatchBuildStatus(project.id, 'failed');
				} else if (watchMessageFinishesProgress(message)) {
					setWatchBuildStatus(
						project.id,
						currentWatchBuild(project.id)?.status === 'failed' ? 'failed' : 'succeeded',
						{
							clear: /watch disabled/i.test(message)
						}
					);
				}
			} catch {
				// Ignore malformed watch messages.
			}
		});
		source.onopen = () => {
			buildStreamErrors = { ...buildStreamErrors, [watchBuildId]: '' };
		};
		source.onerror = () => {
			buildStreamErrors = {
				...buildStreamErrors,
				[watchBuildId]: 'Watch output disconnected. Reconnecting…'
			};
		};
	}

	function syncWatchStreams(projects: ComposeProject[]) {
		const watchingProjectIds = new Set(
			projects.filter((project) => project.watching).map((project) => project.id)
		);

		for (const projectId of watchEventSources.keys()) {
			if (!watchingProjectIds.has(projectId)) {
				closeWatchStream(projectId);
			}
		}

		for (const project of projects) {
			if (project.watching) {
				subscribeToWatch(project);
			}
		}
	}

	async function refreshSystemResources() {
		await uiStateCollection.preload();
		const ui = uiStateCollection.state.get('app');

		if (!ui || disposed || document.hidden || systemResourcesRefreshing) {
			return;
		}

		systemResourcesRefreshing = true;
		try {
			// Use exposed counters only. Docker /system/df walks container filesystems.
			await Promise.allSettled([
				loadSystemInfo(ui).then((info) => {
					if (!disposed) systemInfo = info;
				}),
				loadRuntimeStatus(ui).then((status) => {
					if (!disposed) runtimeStatus = status;
				})
			]);
		} finally {
			systemResourcesRefreshing = false;
		}
	}

	async function refreshSelectedResources() {
		const ui = uiStateCollection.state.get('app');
		const project = selectedProject;

		if (!ui || !project) {
			projectResources = null;
			return;
		}

		if (document.hidden) return;

		const service = selectedResourceService;
		const path = (service ? actionComposePath(project, service) : composeFilePaths(project)[0]) || project.path;

		const request = {
			path,
			...(service ? { services: [service.serviceName] } : {}),
			all: true
		};

		try {
			projectResources = await loadProjectResources(ui, project, {
				...request,
				granularity: 'all'
			});
		} catch {
			try {
				projectResources = await loadProjectResources(ui, project, {
					...request,
					granularity: service ? 'service' : 'project'
				});
			} catch {
				if (!projectResources || (projectResources.project !== project.id && projectResources.project !== project.name)) {
					projectResources = null;
				}
			}
		}
	}

	onMount(() => {
		const handleHashChange = () => {
			diskPageOpen = window.location.hash === '#disk-usage';
			pendingHashSelection = parseSelectionHash(window.location.hash);
			mainViewOpen = Boolean(pendingHashSelection);
		};

		handleHashChange();
		if (!document.hidden) {
			void refresh();
			void refreshBuildState();
			void refreshSystemResources();
			void refreshSelectedResources();
		}
		window.addEventListener('hashchange', handleHashChange);

		const poll = () => {
			if (document.hidden) return;
			const currentUi = uiStateCollection.state.get('app');

			// Builds must still be discovered while a blocking /up request is pending.
			void refreshBuildState();

			if (!currentUi || currentUi.autoRefreshPaused) {
				return;
			}

			void refreshSystemResources();
			if (refreshing) return;
			void refresh({ silent: true });
			void refreshSelectedResources();
		};
		document.addEventListener('visibilitychange', poll);
		const intervalId = window.setInterval(poll, LS_POLL_INTERVAL_MS);

		return () => {
			disposed = true;
			actionTracker.close();
			document.removeEventListener('visibilitychange', poll);
			window.removeEventListener('hashchange', handleHashChange);
			window.clearInterval(intervalId);
			closeAllBuildsStream();
			completedBuildSyncController?.abort();
			completedBuildSyncController = null;
			buildCompletionWaiters.clear();
			for (const source of buildStreamControllers.values()) {
				source.abort();
			}
			buildStreamControllers.clear();
			for (const entry of watchEventSources.values()) {
				entry.source.close();
			}
			watchEventSources.clear();
			for (const source of serviceLogEventSources.values()) {
				source.close();
			}
			serviceLogEventSources.clear();
		};
	});

	$effect(() => {
		const project = selectedProject;
		if (!project || !uiState) return;
		for (const service of selectedServices) {
			if (!serviceLogOpen(project, service)) continue;
			const key = serviceLogKey(project.id, service.id);
			if (!serviceCanStreamLogs(service, builds, activeActions)) {
				closeServiceLogStream(key);
				if (serviceLogStreamErrors[key]) {
					serviceLogStreamErrors = { ...serviceLogStreamErrors, [key]: '' };
				}
			} else if (!serviceLogEventSources.has(key)) {
				subscribeToServiceLogs(project, service);
			}
		}
	});

	$effect(() => {
		const projectId = selectedProjectId;
		const ui = uiState;

		if (!projectId || !ui) {
			processSnapshots = [];
			topError = '';
			topLoading = false;
			return;
		}

		let cancelled = false;
		topLoading = true;
		topError = '';

		void loadProjectProcesses(ui, { id: projectId })
			.then((entries) => {
				if (!cancelled) {
					processSnapshots = entries;
				}
			})
			.catch((error) => {
				if (!cancelled) {
					processSnapshots = [];
					topError = error instanceof Error ? error.message : 'Unable to load processes.';
				}
			})
			.finally(() => {
				if (!cancelled) {
					topLoading = false;
				}
			});

		return () => {
			cancelled = true;
		};
	});

	$effect(() => {
		selectedProjectId;
		selectedContainerId;
		serviceQueryEpoch;
		void refreshSelectedResources();
	});

	const visibleProcessSnapshots = $derived(
		selectedContainerId
			? processSnapshots.filter((entry) => entry.id === selectedContainerId)
			: processSnapshots
	);
	const selectedResourceService = $derived(selectedContainer);
	const descriptorContainerId = $derived(!diskPageOpen &&
		(selectedResourceService?.state === 'running' || selectedResourceService?.state === 'paused')
		? selectedResourceService.containerId : undefined);
	const descriptorUrl = $derived(uiState
		? fileDescriptorUrl(uiState.serverUrl, uiState.apiVersion, descriptorContainerId) : null);
	const descriptorReady = $derived(runtimeStatus?.phase === 'healthy' && !uiState?.autoRefreshPaused);
	const descriptorScope = $derived((descriptorUrl ?? '') + '|' + (runtimeStatus?.bootId ?? ''));
	const descriptorSnapshot = $derived(descriptorReady && descriptorReading && descriptorReading.scope === descriptorScope
		? descriptorReading.snapshot : null);
	$effect(() => {
		const url = descriptorUrl;
		const scope = descriptorScope;
		if (!browser || !descriptorReady || !url) return;
		return pollFileDescriptors(url, (snapshot) => { descriptorReading = { scope, snapshot }; },
			{ visible: () => !document.hidden });
	});

	function numberValue(...values: unknown[]) {
		for (const value of values) {
			if (value === null || value === undefined || value === '') {
				continue;
			}

			const number = typeof value === 'number' ? value : Number(value);

			if (Number.isFinite(number)) {
				return number;
			}
		}

		return undefined;
	}

	function parseByteString(value: unknown) {
		if (typeof value === 'number') {
			return Number.isFinite(value) ? value : undefined;
		}

		if (typeof value !== 'string') {
			return undefined;
		}

		const match = value.trim().match(/^([\d.]+)\s*([kmgtp]?i?b?)?$/i);

		if (!match) {
			return numberValue(value);
		}

		const amount = Number(match[1]);

		if (!Number.isFinite(amount)) {
			return undefined;
		}

		const unit = (match[2] || 'b').toLowerCase();
		const multipliers: Record<string, number> = {
			b: 1,
			k: 1024,
			kb: 1024,
			kib: 1024,
			m: 1024 ** 2,
			mb: 1024 ** 2,
			mib: 1024 ** 2,
			g: 1024 ** 3,
			gb: 1024 ** 3,
			gib: 1024 ** 3,
			t: 1024 ** 4,
			tb: 1024 ** 4,
			tib: 1024 ** 4,
			p: 1024 ** 5,
			pb: 1024 ** 5,
			pib: 1024 ** 5
		};

		return amount * (multipliers[unit] ?? 1);
	}

	function nestedValue(source: unknown, path: string) {
		let cursor = source as Record<string, unknown> | undefined;

		for (const part of path.split('.')) {
			if (!cursor || typeof cursor !== 'object') {
				return undefined;
			}

			cursor = cursor[part] as Record<string, unknown> | undefined;
		}

		return cursor as unknown;
	}

	function recordValue(source: unknown, path?: string) {
		const value = path ? nestedValue(source, path) : source;
		return value && typeof value === 'object' ? (value as Record<string, unknown>) : undefined;
	}

	function recordCandidates(source: unknown, ...paths: string[]) {
		const candidates = [recordValue(source), ...paths.map((path) => recordValue(source, path))];
		const seen = new Set<Record<string, unknown>>();

		return candidates.filter((candidate): candidate is Record<string, unknown> => {
			if (!candidate || seen.has(candidate)) {
				return false;
			}

			seen.add(candidate);
			return true;
		});
	}

	function nestedNumberFromCandidates(candidates: Record<string, unknown>[], ...paths: string[]) {
		for (const candidate of candidates) {
			const value = nestedNumber(candidate, ...paths);

			if (value !== undefined) {
				return value;
			}
		}

		return undefined;
	}

	function nestedNumber(source: unknown, ...paths: string[]) {
		for (const path of paths) {
			const cursor = nestedValue(source, path);
			const value = numberValue(cursor) ?? parseByteString(cursor);

			if (value !== undefined) {
				return value;
			}
		}

		return undefined;
	}

	function formatPercent(value: number | undefined) {
		return value === undefined ? '...' : `${Math.max(0, value).toFixed(value >= 10 ? 0 : 1)}%`;
	}

	function formatCores(value: number | undefined) {
		if (value === undefined) {
			return '...';
		}

		return `${Math.max(0, value).toFixed(value >= 10 ? 0 : 2)} cores`;
	}

	function formatBytes(value: number | undefined) {
		if (value === undefined) {
			return '...';
		}

		const units = ['B', 'KB', 'MB', 'GB', 'TB'];
		let amount = Math.max(0, value);
		let unit = 0;

		while (amount >= 1024 && unit < units.length - 1) {
			amount /= 1024;
			unit += 1;
		}

		return `${amount.toFixed(amount >= 10 || unit === 0 ? 0 : 1)} ${units[unit]}`;
	}

	async function showResourceBuildFailure(build: ComposeBuild) {
		const project = [...projectsCollection.state.values()].find(
			(entry) => entry.id === build.projectId || entry.name === build.projectName
		);
		if (!project) return;
		if (!visibleProjects.some((entry) => entry.id === project.id)) {
			updateUiState({ filter: '' });
		}
		handleProjectSelect(project.id);
		buildPanels = { ...buildPanels, [build.id]: true };
		await tick();
		document.getElementById(`build-${build.id}`)?.scrollIntoView({ block: 'start' });
	}

	function systemCpuCount() {
		return nestedNumberFromCandidates(
			recordCandidates(systemInfo, 'data', 'system', 'info', 'host'),
			'NCPU',
			'nCPU',
			'cpuCount',
			'cpus',
			'CPUCount',
			'cpu.count',
			'host.cpuCount'
		);
	}

	function systemMemoryBytes() {
		return nestedNumberFromCandidates(
			recordCandidates(systemInfo, 'data', 'system', 'info', 'host'),
			'MemTotal',
			'memTotal',
			'memoryBytes',
			'memoryTotalBytes',
			'totalMemoryBytes',
			'host.memoryBytes',
			'host.memoryTotalBytes'
		);
	}

	function usageCpuPercent(usage: ResourceUsage | undefined, utilization: ResourceUtilization | undefined, limits: ResourceLimits | undefined) {
		if (utilization?.cpuLimitPercent !== undefined) {
			return utilization.cpuLimitPercent;
		}

		const raw = usage?.cpuPercent;
		const limitedCores = limits?.cpuCores;

		if (raw === undefined) {
			return undefined;
		}

		if (limitedCores && limitedCores > 0) {
			return raw / limitedCores;
		}

		const cpus = systemCpuCount();
		return cpus && cpus > 0 ? raw / cpus : raw;
	}

	function usageMemoryPercent(usage: ResourceUsage | undefined, utilization: ResourceUtilization | undefined, limits: ResourceLimits | undefined) {
		if (utilization?.memoryLimitPercent !== undefined) {
			return utilization.memoryLimitPercent;
		}

		if (usage?.memoryPercent !== undefined) {
			return usage.memoryPercent;
		}

		const used = usage?.memoryBytes;
		const limit = limits?.memoryBytes || usage?.memoryLimitBytes || systemMemoryBytes();
		return used !== undefined && limit ? (used / limit) * 100 : undefined;
	}

	function usageHasNumbers(usage: ResourceUsage | undefined) {
		return Boolean(usage && Object.values(usage).some((value) => typeof value === 'number' && Number.isFinite(value)));
	}

	function aggregateResourceUsage(entries: Array<{ usage?: ResourceUsage }> | undefined) {
		if (!entries?.length) {
			return undefined;
		}

		const totals: ResourceUsage = {};
		let seen = false;
		const keys: Array<keyof ResourceUsage> = [
			'cpuPercent',
			'memoryBytes',
			'memoryLimitBytes',
			'networkRxBytes',
			'networkTxBytes',
			'blockReadBytes',
			'blockWriteBytes',
			'pidsCurrent'
		];

		for (const entry of entries) {
			for (const key of keys) {
				const value = entry.usage?.[key];

				if (typeof value === 'number' && Number.isFinite(value)) {
					totals[key] = (totals[key] ?? 0) + value;
					seen = true;
				}
			}
		}

		return seen ? totals : undefined;
	}

	function aggregateResourceLimits(entries: Array<{ limits?: ResourceLimits }> | undefined) {
		if (!entries?.length) {
			return undefined;
		}

		const totals: Record<string, number> = {};
		let seen = false;
		const keys = [
			'memoryBytes',
			'memoryReservationBytes',
			'memorySwapBytes',
			'nanoCpus',
			'cpuCores',
			'pidsLimit'
		] as const;

		for (const entry of entries) {
			for (const key of keys) {
				const value = entry.limits?.[key];

				if (typeof value === 'number' && Number.isFinite(value) && value > 0) {
					totals[key] = (totals[key] ?? 0) + value;
					seen = true;
				}
			}
		}

		return seen ? (totals as ResourceLimits) : undefined;
	}

	function resourceMetrics(
		usage: ResourceUsage | undefined,
		limits: ResourceLimits | undefined,
		utilization: ResourceUtilization | undefined,
		scope: string
	): ResourceMetric[] {
		const cpu = usageCpuPercent(usage, utilization, limits);
		const memory = usageMemoryPercent(usage, utilization, limits);
		const diskBytes = usage ? (usage.blockReadBytes ?? 0) + (usage.blockWriteBytes ?? 0) : undefined;
		const cpuCores = usage?.cpuPercent !== undefined ? usage.cpuPercent / 100 : undefined;
		const memoryLimit = limits?.memoryBytes || usage?.memoryLimitBytes || systemMemoryBytes();

		return [
			{
				label: 'CPU',
				value: formatPercent(cpu),
				tooltip: `${scope} CPU\n${formatCores(cpuCores)} / ${limits?.cpuCores ? `${limits.cpuCores} cores` : `${systemCpuCount() ?? '—'} VM CPUs`}`,
				percent: cpu
			},
			{
				label: 'MEM',
				value: memory === undefined ? formatBytes(usage?.memoryBytes) : formatPercent(memory),
				tooltip: `${scope} memory\n${formatBytes(usage?.memoryBytes)} / ${formatBytes(memoryLimit)}`,
				percent: memory
			},
			{
				label: 'HD',
				value: formatBytes(diskBytes),
				tooltip: `${scope} disk I/O\nRead ${formatBytes(usage?.blockReadBytes)}\nWrite ${formatBytes(usage?.blockWriteBytes)}`
			}
		];
	}

	function monitoringGroups() {
		const groups = [];
		if (runtimeStatus === null || runtimeStatus.hostResources) {
			groups.push({ label: 'Host', metrics: hostMetrics() });
		}
		groups.push({
			label: 'VM',
			metrics: vmMetrics().map((metric) =>
				metric.label === 'DISK FREE' ? { ...metric, onclick: openDiskUsage } : metric
			)
		});
		if (selectedProject) {
			groups.push({
				label: selectedResourceService ? 'Service' : 'Project',
				metrics: selectedResourceMetrics()
			});
		}
		const failures: ResourceMetric[] = [];
		if (diskBuildFailure) {
			const failedBuild = diskBuildFailure.build;
			failures.push({
				label: 'Build out of disk space',
				value: failedBuild.targetName || failedBuild.projectName,
				tooltip: diskBuildFailure.message,
				pressure: 'critical',
				onclick: () => void showResourceBuildFailure(failedBuild)
			});
		}
		if (memoryBuildFailure) {
			const failedBuild = memoryBuildFailure.build;
			failures.push({
				label: 'Build out of memory',
				value: failedBuild.targetName || failedBuild.projectName,
				tooltip: memoryBuildFailure.message,
				pressure: 'critical',
				onclick: () => void showResourceBuildFailure(failedBuild)
			});
		}
		if (failures.length) groups.push({ label: 'Builds', metrics: failures });
		return groups;
	}

	function vmMetrics(): ResourceMetric[] {
		const systemCandidates = recordCandidates(systemInfo, 'data', 'system', 'info', 'host');
		const cpu = nestedNumberFromCandidates(systemCandidates, 'cpuPercent', 'CPUPercent', 'usage.cpuPercent', 'host.cpuPercent');
		const cpuCount = systemCpuCount();
		const containerMemoryUsed = nestedNumberFromCandidates(
			systemCandidates,
			'memoryUsedBytes',
			'MemUsed',
			'usage.memoryBytes',
			'host.memoryUsedBytes'
		);
		const memoryTotal = runtimeStatus?.memoryTotalBytes ?? systemMemoryBytes();
		const memoryUsed =
			runtimeStatus?.memoryAvailableBytes !== undefined && memoryTotal !== undefined
				? Math.max(0, memoryTotal - runtimeStatus.memoryAvailableBytes)
				: containerMemoryUsed;
		const memory =
			memoryUsed !== undefined && memoryTotal ? (memoryUsed / memoryTotal) * 100 : undefined;

		return [
			{
				label: 'CPU',
				value: formatPercent(cpu),
				tooltip: `VM CPU\n${formatPercent(cpu)} · ${cpuCount ?? '—'} CPUs`,
				percent: cpu
			},
			{
				label: 'MEM',
				value:
					memory === undefined ? formatBytes(memoryUsed ?? memoryTotal) : formatPercent(memory),
				tooltip: `VM memory\n${formatBytes(memoryUsed)} / ${formatBytes(memoryTotal)}`,
				percent: memory
			},
			...vmDiskMetrics(runtimeStatus?.vmResources, formatBytes),
			...vmHostMetrics(runtimeStatus?.vmResources, formatBytes),
			vmDescriptorMetric(descriptorSnapshot),
			...((runtimeStatus?.oomKillCount ?? 0) > 0
				? [
						{
							label: 'OOM',
							value: String(runtimeStatus?.oomKillCount),
							tooltip: `OOM kills since boot\n${runtimeStatus?.oomKillCount}`,
							pressure: 'warning' as const
						}
					]
				: [])
		];
	}

	function hostMetrics(): ResourceMetric[] {
		const resources = runtimeStatus?.hostResources;
		const memory =
			resources?.memoryUsedBytes !== undefined && resources.memoryTotalBytes
				? (resources.memoryUsedBytes / resources.memoryTotalBytes) * 100
				: undefined;
		const disk =
			resources?.diskUsedBytes !== undefined && resources.diskTotalBytes
				? (resources.diskUsedBytes / resources.diskTotalBytes) * 100
				: undefined;

		return [
			{
				label: 'CPU',
				value: formatPercent(resources?.cpuPercent),
				tooltip: `Host CPU\n${formatPercent(resources?.cpuPercent)} · ${resources?.cpuCount ?? '—'} CPUs`,
				percent: resources?.cpuPercent
			},
			{
				label: 'MEM',
				value:
					memory === undefined
						? formatBytes(resources?.memoryUsedBytes ?? resources?.memoryTotalBytes)
						: formatPercent(memory),
				tooltip: `Host memory\n${formatBytes(resources?.memoryUsedBytes)} / ${formatBytes(resources?.memoryTotalBytes)}`,
				percent: memory
			},
			{
				label: 'HD',
				value:
					disk === undefined
						? formatBytes(resources?.diskUsedBytes ?? resources?.diskTotalBytes)
						: formatPercent(disk),
				tooltip: `Host disk\n${formatBytes(resources?.diskUsedBytes)} / ${formatBytes(resources?.diskTotalBytes)}`,
				percent: disk
			}
		];
	}

	function selectedResourceMetrics() {
		if (!selectedProject) {
			return [];
		}

		const watcherMetric = selectedResourceService
			? serviceWatcherMetric(descriptorSnapshot, selectedResourceService.containerId) : null;
		const descriptorMetrics = selectedResourceService
			? [serviceDescriptorMetric(descriptorSnapshot, selectedResourceService.containerId),
				...(watcherMetric ? [watcherMetric] : [])] : [];
		if (!projectResources) {
			return [...resourceMetrics(undefined, undefined, undefined, selectedProject.name), ...descriptorMetrics];
		}

		if (selectedResourceService) {
			const container = projectResources.containers?.find(
				(entry) =>
					entry.id === selectedResourceService.id ||
					entry.name === selectedResourceService.containerName ||
					entry.service === selectedResourceService.serviceName
			);
			const service = projectResources.services?.find((entry) => entry.name === selectedResourceService.serviceName);
			const usage = container?.usage ?? service?.usage;
			const limits = container?.limits ?? service?.limits;
			const utilization = container?.utilization ?? service?.utilization;

			return [...resourceMetrics(usage, limits, utilization, selectedResourceService.serviceName), ...descriptorMetrics];
		}

		const summaryUsage = projectResources.projectSummary?.usage;
		const summaryLimits = projectResources.projectSummary?.limits;
		const usage = usageHasNumbers(summaryUsage)
			? summaryUsage
			: aggregateResourceUsage(projectResources.containers) ?? aggregateResourceUsage(projectResources.services);
		const limits =
			summaryLimits ??
			aggregateResourceLimits(projectResources.containers) ??
			aggregateResourceLimits(projectResources.services);

		return resourceMetrics(
			usage,
			limits,
			projectResources.projectSummary?.utilization,
			selectedProject.name
		);
	}

	function splitShellWords(value: string) {
		const tokens = value.match(/"[^"]*"|'[^']*'|\S+/g) ?? [];
		return tokens.map((token) => token.replace(/^['"]|['"]$/g, ''));
	}

	function parseCommand(raw: string): ParsedCommand | null {
		const normalized = raw.trim();

		if (!normalized) {
			return null;
		}

		const tokens = splitShellWords(normalized);
		const executable = tokens[0] ?? '';

		if (!executable) {
			return null;
		}

		const lastSlash = executable.lastIndexOf('/');
		const commandPath = lastSlash > 0 ? executable.slice(0, lastSlash) : '';
		const commandName = lastSlash >= 0 ? executable.slice(lastSlash + 1) : executable;
		const argString = tokens.slice(1).join(' ');

		return {
			raw: normalized,
			commandName,
			commandPath,
			argString
		};
	}

	function processFields(entry: ComposeProcessSnapshot, process: string[]) {
		return entry.titles.reduce<ProcessField[]>((fields, title, index) => {
			const value = process[index];

			if (!value || title === 'CMD') {
				return fields;
			}

			fields.push({ label: title, value });
			return fields;
		}, []);
	}

	function processCommand(entry: ComposeProcessSnapshot, process: string[]) {
		const commandIndex = entry.titles.indexOf('CMD');

		if (commandIndex < 0) {
			return null;
		}

		return parseCommand(process[commandIndex] ?? '');
	}

	function processPid(entry: ComposeProcessSnapshot, process: string[]) {
		const pidIndex = entry.titles.findIndex((title) => title.toLowerCase() === 'pid');
		const pid = pidIndex >= 0 ? Number(process[pidIndex]) : NaN;
		return Number.isFinite(pid) && pid > 0 ? pid : undefined;
	}

	function serviceForProcess(entry: ComposeProcessSnapshot) {
		return selectedServices.find(
			(service) =>
				service.id === entry.containerId ||
				service.containerName === entry.containerName ||
				service.serviceName === entry.serviceName
		);
	}

	async function killProcess(project: ComposeProject | undefined, entry: ComposeProcessSnapshot, process: string[], hard: boolean) {
		if (!project || !uiState) {
			return;
		}

		const pid = processPid(entry, process);
		const service = serviceForProcess(entry);

		if (!pid) {
			reportActionError(project, 'Kill failed', 'No PID column found for this process.');
			return;
		}

		try {
			await killProjectProcess(uiState, project, {
				path: service ? actionComposePath(project, service) || service.composePath || project.path : project.path,
				container: entry.containerId || entry.containerName,
				service: service?.serviceName || entry.serviceName,
				pid,
				signal: hard ? 'SIGKILL' : 'SIGTERM',
				hard
			});
			await loadProjectProcesses(uiState, { id: project.id }).then((entries) => {
				processSnapshots = entries;
			});
			appendLog(project.id, 'ok', `${hard ? 'Hard killed' : 'Killed'} PID ${pid}.`);
		} catch (error) {
			reportActionError(project, hard ? 'Hard kill failed' : 'Kill failed', errorMessage(error, `Failed to kill PID ${pid}.`));
		}
	}

	function projectFirstRunningService(project: ComposeProject): ComposeService | undefined {
		const sortBy = uiState?.sortBy ?? 'status';
		const entries = sidebarServices
			.filter((service) => service.projectId === project.id)
			.sort((left, right) => {
				if (sortBy === 'status') {
					return (
						serviceStateRank(left.state, servicePendingStatusLabel(project, left)) -
							serviceStateRank(right.state, servicePendingStatusLabel(project, right)) ||
						left.serviceName.localeCompare(right.serviceName) ||
						left.containerName.localeCompare(right.containerName)
					);
				}

				return (
					left.serviceName.localeCompare(right.serviceName) ||
					left.containerName.localeCompare(right.containerName)
				);
			});

		return entries.find((service) => service.state === 'running');
	}

	function projectAggregateState(project: ComposeProject) {
		if (projectRestarting(project)) return 'restarting';
		const states = projectStates(project);
		return states.size === 1 ? [...states][0] : 'mixed';
	}

	function projectRowStatusLabel(project: ComposeProject) {
		if (latestBuildFailure(builds, project)) return 'Build failed';
		if (project.servicesError) return 'Services unavailable';
		if (project.containersOnly) return 'Containers only';
		if (project.configError) return 'Config error';
		const matches = [...project.statusLabel.matchAll(/([a-z-]+)(?:\((\d+)\))?/gi)];

		if (matches.length !== 1) {
			return project.statusLabel;
		}

		const label = matches[0]?.[1]?.trim();
		return label || project.statusLabel;
	}

	function shouldShowProjectRowStatus(project: ComposeProject) {
		if (
			projectPendingStatusLabel(project) ||
			latestBuildFailure(builds, project) ||
			project.servicesError ||
			project.configError
		) {
			return true;
		}

		const matches = [...project.statusLabel.matchAll(/([a-z-]+)(?:\((\d+)\))?/gi)];

		if (matches.length !== 1) {
			return true;
		}

		const normalized = normalizeProjectStatusState(matches[0]?.[1] ?? '');
		return (
			normalized !== 'running' &&
			normalized !== 'paused' &&
			normalized !== 'exited' &&
			normalized !== 'uncreated'
		);
	}

	const checkoutLabels = { fork: 'Local fork', workspace: 'Linked jj workspace' };

	function projectRowTooltipText(project: ComposeProject) {
		const detail = (project.servicesError || project.configError)?.split('\n')[0];
		const checkout = project.checkoutKind && checkoutLabels[project.checkoutKind];
		return [project.name, checkout, projectDisplayStatusLabel(project), detail].filter(Boolean).join('\n');
	}

	function projectIconTone(project: ComposeProject) {
		const projectServices = sidebarServices.filter((service) => service.projectId === project.id);
		if (projectStartButtonSpinning(project)) {
			const transitioningServiceIds = projectServices
				.filter((service) => serviceStartButtonSpinning(project, service))
				.map((service) => service.id);

			return hasFailedServicesOutsideTransition(projectServices, transitioningServiceIds)
				? 'project-icon-exited'
				: 'project-icon-neutral';
		}
		if (latestBuildFailure(builds, project)) return 'project-icon-exited';
		if (project.configError || project.servicesError) {
			return projectConfigBroken(project) ? 'project-icon-exited' : 'project-icon-warning';
		}
		const aggregateState = projectAggregateState(project);

		if (aggregateState === 'running') {
			return 'project-icon-running';
		}

		if (aggregateState === 'paused') {
			return 'project-icon-paused';
		}

		if (aggregateState === 'uncreated') {
			return 'project-icon-uncreated';
		}

		if (
			aggregateState === 'exited' &&
			areProjectServicesStoppedWithoutError(projectServices)
		) {
			return 'project-icon-uncreated';
		}

		if (aggregateState === 'created' || aggregateState === 'unknown') {
			return 'project-icon-neutral';
		}

		if (aggregateState === 'mixed') {
			return 'project-icon-warning';
		}

		return 'project-icon-exited';
	}

	function projectStateChipClass(project: ComposeProject | undefined) {
		if (!project) {
			return '';
		}

		const aggregateState = projectAggregateState(project);

		if (aggregateState === 'running') {
			return 'state-chip-running';
		}

		if (aggregateState === 'paused') {
			return 'state-chip-paused';
		}

		if (aggregateState === 'uncreated') {
			return 'state-chip-uncreated';
		}

		if (aggregateState === 'created') {
			return 'state-chip-created';
		}

		if (aggregateState === 'unknown') {
			return 'state-chip-unknown';
		}

		if (aggregateState === 'mixed') {
			return 'state-chip-mixed';
		}

		return 'state-chip-exited';
	}

	function serviceStateTone(service: ComposeService) {
		if (service.state === 'running') {
			return 'service-state-running';
		}

		if (service.state === 'paused') {
			return 'service-state-paused';
		}

		if (service.state === 'uncreated') {
			return 'service-state-uncreated';
		}

		return 'service-state-exited';
	}

	function serviceStateIcon(service: ComposeService) {
		if (service.state === 'uncreated') {
			return 'dotted-circle';
		}

		if (service.state === 'paused') {
			return 'pause';
		}

		if (service.state === 'running') {
			return 'play';
		}

		return 'stop';
	}

	function serviceStateChipClass(service: ComposeService) {
		if (service.state === 'running') {
			return 'state-chip-running';
		}

		if (service.state === 'paused') {
			return 'state-chip-paused';
		}

		if (service.state === 'uncreated') {
			return 'state-chip-uncreated';
		}

		if (service.state === 'created') {
			return 'state-chip-created';
		}

		if (service.state === 'unknown') {
			return 'state-chip-unknown';
		}

		return 'state-chip-exited';
	}

	function errorMessage(error: unknown, fallback: string) {
		if (error instanceof Error && error.message.trim()) {
			return error.message.trim();
		}

		return fallback;
	}

	function dismissToast(id: string) {
		toasts = toasts.filter((toast) => toast.id !== id);
	}

	function showToast(level: Toast['level'], title: string, message: string) {
		const id = `${Date.now()}:${toastSequence++}`;
		toasts = [...toasts.slice(-3), { id, level, title, message }];
		setTimeout(() => dismissToast(id), 8000);
	}

	function reportActionError(project: ComposeProject, title: string, message: string) {
		appendLog(project.id, 'error', message);
		showToast('error', title, message);
	}

	function wait(ms: number) {
		return new Promise((resolve) => setTimeout(resolve, ms));
	}

	function projectServiceSnapshot(projectId: string, serviceNames?: string[], serviceId?: string) {
		return [...servicesCollection.state.values()].filter((service) => {
			if (service.projectId !== projectId) {
				return false;
			}

			if (serviceId && service.id !== serviceId) {
				return false;
			}

			if (serviceNames?.length && !serviceNames.includes(service.serviceName)) {
				return false;
			}

			return true;
		}) as ComposeService[];
	}

	function serviceStateMatches(
		service: ComposeService,
		expected: 'running' | 'stopped'
	) {
		if (expected === 'stopped') {
			return !['running', 'paused', 'restarting'].includes(service.state);
		}

		return service.state === expected;
	}

	async function reloadAfterAction(projectId: string) {
		invalidateProjectServices(projectId);
		await reloadProjectServices([projectId]);
		serviceQueryEpoch += 1;
		const error = projectsCollection.state.get(projectId)?.servicesError;
		if (error) throw new Error(error);
	}

	async function settleProjectServices(
		projectId: string,
		expected: 'running' | 'stopped',
		serviceNames?: string[],
		serviceId?: string
	) {
		for (let attempt = 0; attempt < ACTION_SETTLE_ATTEMPTS; attempt += 1) {
			await reloadAfterAction(projectId);

			const services = projectServiceSnapshot(projectId, serviceNames, serviceId);

			if (services.length && services.every((service) => serviceStateMatches(service, expected))) {
				return;
			}

			if (attempt < ACTION_SETTLE_ATTEMPTS - 1) {
				await wait(ACTION_SETTLE_DELAY_MS);
			}
		}

		if (expected === 'stopped') {
			throw new Error(
				`${serviceNames?.join(', ') || projectId} did not stop. The container may still be restarting; try stopping it again.`
			);
		}
	}

	async function refresh(options?: { silent?: boolean }) {
		if (!uiState) {
			return;
		}

		refreshing = true;
		if (!options?.silent) {
			setConnectionState('connecting', 'Connecting to the local Compose service.');
		}

		try {
			await checkHealth(uiState);
			const result = await refreshProjectsFromServer(uiState);
			const nextSections = projectSections(result.projects, uiState.filter, collapsedGroups);
			const foreground = new Set<string>();
			if (selectedProjectId) foreground.add(selectedProjectId);
			for (const section of nextSections) {
				if (!section.expanded) continue;
				for (const { project } of section.rows) {
					if (expandedProjectIds.has(project.id)) foreground.add(project.id);
				}
			}
			const extraRunningProjectIds = result.projects
				.filter((project) => {
					if (foreground.has(project.id)) return false;
					const aggregate = projectAggregateState(project);
					return aggregate === 'running' || aggregate === 'mixed';
				})
				.map((project) => project.id);

			hydrateProjects(result.projects, result.services, new Set([...foreground, ...extraRunningProjectIds]));
			syncWatchStreams(result.projects);
			invalidateProjectServices();

			if (foreground.size) {
				await reloadProjectServices([...foreground]);
				serviceQueryEpoch += 1;
			}

			if (extraRunningProjectIds.length) {
				void reloadProjectServices(extraRunningProjectIds)
					.then(() => {
						serviceQueryEpoch += 1;
					})
					.catch(() => {});
			}

			if (!options?.silent || uiState.status !== 'connected') {
				setConnectionState('connected', 'Connected and synchronized.');
			}

		} catch (error) {
			const message = errorMessage(error, 'Server unavailable');
			setConnectionState('error', `Local Compose service unavailable. ${message}`);

			if (!options?.silent && selectedProjectId) {
				appendLog(selectedProjectId, 'error', `Unavailable. ${message}`);
			}
		} finally {
			refreshing = false;
		}
	}

	async function syncAfterAction(
		project: ComposeProject,
		logMessage: string,
		options?: {
			serviceNames?: string[];
			serviceId?: string;
			settleState?: 'running' | 'stopped';
		}
	) {
		await refresh();

		if (options?.settleState) {
			await settleProjectServices(
				project.id,
				options.settleState,
				options.serviceNames,
				options.serviceId
			);
		} else {
			await reloadAfterAction(project.id);
		}

		await refreshBuildState();
		appendLog(project.id, 'ok', logMessage);
	}

	async function startProjectAndAwaitBuild(
		project: ComposeProject,
		path: string,
		watching: boolean,
		service?: ComposeService
	) {
		if (!uiState) return;
		const startResult = await startProject(uiState, {
			project: project.name,
			path,
			watch: watching,
			services: service ? [service.serviceName] : undefined,
			async: !watching
		});
		registerStartedBuild(project, startResult, service);
		if (startResult.accepted && startResult.buildId) {
			const status = await waitForBuildCompletion(startResult.buildId);
			if (status === 'failed') {
				throw new Error(
					`Build failed for ${service?.serviceName ?? project.name}. See build output.`
				);
			}
		}
	}

	function actionsFor(project: ComposeProject, service?: ComposeService) {
		return service
			? getServiceActions(project, service)
			: getProjectActions(project);
	}

	async function handleStop(project = selectedProject, service?: ComposeService) {
		if (!project || !uiState) {
			return;
		}
		const actions = actionsFor(project, service);
		if (actions.stop.kind !== 'enabled') {
			return;
		}

		const serviceNames = service ? [service.serviceName] : undefined;
		const release = actionTracker.acquire({
			kind: 'stop',
			projectId: project.id,
			serviceId: service?.id
		});
		if (!release) return;

		try {
			const actionPath = actionComposePath(project, service);
			if (!actionPath) {
				throw new Error(`No compose file path available for ${service?.serviceName ?? project.name}.`);
			}
			await stopServices(uiState, actionTarget(project, actionPath), serviceNames);
			await syncAfterAction(project, `Stopped ${service?.serviceName ?? project.name}.`, {
				serviceNames,
				serviceId: service?.id,
				settleState: 'stopped'
			});
			setConnectionState('connected', `Stopped ${service?.serviceName ?? project.name}.`);
		} catch (error) {
			const message = errorMessage(error, `Failed to stop ${service?.serviceName ?? project.name}.`);
			reportActionError(project, 'Stop failed', message);
		} finally {
			release();
			void refreshBuildState();
		}
	}

	async function handleStart(project = selectedProject, service?: ComposeService) {
		if (!project || !uiState) {
			return;
		}
		const actions = actionsFor(project, service);
		if (actions.start.kind !== 'enabled') {
			return;
		}

		const serviceNames = service ? [service.serviceName] : undefined;
		const release = actionTracker.acquire({
			kind: 'start',
			projectId: project.id,
			serviceId: service?.id
		});
		if (!release) return;

		try {
			const actionPath = actionComposePath(project, service);
			if (!actionPath) {
				throw new Error(`No compose file path available for ${service?.serviceName ?? project.name}.`);
			}

			if (service && service.state === 'uncreated') {
				await startProjectAndAwaitBuild(
					project,
					actionPath,
					isServiceIndependentlyWatched(project, service.serviceName),
					service
				);
				await syncAfterAction(project, `Started ${service.serviceName} in ${project.name} via /up.`, {
					serviceNames,
					serviceId: service.id,
					settleState: 'running'
				});
				setConnectionState('connected', `Started ${service.serviceName}.`);
			} else if (service) {
				await startContainer(uiState, actionTarget(project, actionPath), service.containerId);
				await syncAfterAction(
					project,
					`Started container ${service.containerName} in ${project.name}.`,
					{
						serviceNames,
						serviceId: service.id,
						settleState: 'running'
					}
				);
				setConnectionState('connected', `Started ${service.serviceName}.`);
			} else if (project.containersOnly) {
				await startServices(uiState, project);
				await syncAfterAction(project, `Started existing containers in ${project.name}.`, { settleState: 'running' });
				setConnectionState('connected', `Started ${project.name}.`);
			} else {
				await startProjectAndAwaitBuild(project, actionPath, isProjectWatchActive(project));
				await syncAfterAction(project, `Started ${project.name} via /up --build.`, {
					settleState: 'running'
				});
				setConnectionState('connected', `Started ${project.name}.`);
			}
		} catch (error) {
			const message = errorMessage(error, `Failed to start ${service?.serviceName ?? project.name}.`);
			reportActionError(project, 'Start failed', message);
		} finally {
			release();
			void refreshBuildState();
		}
	}

	async function handleStartStopToggle(project = selectedProject, service?: ComposeService) {
		if (!project) {
			return;
		}
		const actions = actionsFor(project, service);
		if (actions.primary.operation === 'stop') {
			await handleStop(project, service);
		} else {
			await handleStart(project, service);
		}
	}

	async function handleStartWithoutRebuild(project = selectedProject, service?: ComposeService) {
		if (!project || !uiState) {
			return;
		}
		const actions = actionsFor(project, service);
		if (actions.startWithoutRebuild.kind !== 'enabled') {
			return;
		}

		const serviceNames = service ? [service.serviceName] : undefined;
		const release = actionTracker.acquire({
			kind: 'up-no-build',
			projectId: project.id,
			serviceId: service?.id
		});
		if (!release) return;

		try {
			const actionPath = actionComposePath(project, service);
			if (!actionPath) {
				throw new Error(`No compose file path available for ${service?.serviceName ?? project.name}.`);
			}

			const watchFlag = projectWatchActive(project, service);
			await startProject(uiState, {
				project: project.name,
				path: actionPath,
				watch: watchFlag,
				services: serviceNames,
				build: false
			});
			await syncAfterAction(
				project,
				`Started ${service?.serviceName ?? project.name} without rebuilding.`,
				{
					serviceNames,
					serviceId: service?.id,
					settleState: 'running'
				}
			);
			setConnectionState(
				'connected',
				`Started ${service?.serviceName ?? project.name} without rebuilding.`
			);
		} catch (error) {
			const message = errorMessage(
				error,
				`Failed to start ${service?.serviceName ?? project.name} without rebuilding.`
			);
			reportActionError(project, 'Start failed', message);
		} finally {
			release();
			void refreshBuildState();
		}
	}

	async function handleRestart(project = selectedProject, service?: ComposeService) {
		if (!project || !uiState || actionPending(project, service)) {
			return;
		}
		const actions = actionsFor(project, service);
		if (actions.restart.kind !== 'enabled') {
			return;
		}

		const serviceNames = service ? [service.serviceName] : undefined;
		const targetName = service?.serviceName ?? project.name;
		const keepWatching = projectWatchActive(project, service);
		const release = actionTracker.acquire({
			kind: 'restart',
			projectId: project.id,
			serviceId: service?.id
		});
		if (!release) return;

		try {
			const actionPath = actionComposePath(project, service);
			if (!actionPath) {
				throw new Error(`No compose file path available for ${targetName}.`);
			}

			if (project.containersOnly) {
				await restartServices(uiState, project, serviceNames);
			} else {
				await startProjectAndAwaitBuild(project, actionPath, keepWatching, service);
			}
			const message = project.containersOnly
				? `Restarted existing containers in ${targetName}.`
				: `Recreated ${targetName} via /up ${keepWatching ? '--watch ' : ''}--build.`;
			await syncAfterAction(project, message, {
				serviceNames,
				serviceId: service?.id,
				settleState: 'running'
			});
			setConnectionState('connected', `Restarted ${targetName}.`);
		} catch (error) {
			const message = errorMessage(error, `Failed to restart ${targetName}.`);
			reportActionError(project, 'Restart failed', message);
		} finally {
			release();
			void refreshBuildState();
		}
	}

	async function handleRemove(project = selectedProject, service?: ComposeService) {
		if (!project || !uiState || actionPending(project, service)) {
			return;
		}

		const targetName = service?.serviceName ?? project.name;
		const actions = actionsFor(project, service);
		const confirmed = window.confirm(actions.removeConfirmMessage);

		if (!confirmed) {
			return;
		}

		const serviceNames = service ? [service.serviceName] : undefined;
		const release = actionTracker.acquire({
			kind: 'remove',
			projectId: project.id,
			serviceId: service?.id
		});
		if (!release) return;

		try {
			const actionPath = actionComposePath(project, service);
			if (!actionPath) {
				throw new Error(`No compose file path available for ${targetName}.`);
			}

			await removeServices(uiState, actionTarget(project, actionPath), serviceNames);

			await syncAfterAction(project, `Removed ${targetName}.`, {
				serviceNames,
				serviceId: service?.id
			});
			setConnectionState('connected', `Removed ${targetName}.`);
		} catch (error) {
			const message = errorMessage(error, `Failed to remove ${targetName}.`);
			reportActionError(project, 'Remove failed', message);
		} finally {
			release();
			void refreshBuildState();
		}
	}

	async function handlePause(operation: 'pause' | 'unpause', project: ComposeProject, service?: ComposeService) {
		if (!project || !uiState) {
			return;
		}

		const actions = actionsFor(project, service);
		const isUnpause = operation === 'unpause';
		if (actions[operation].kind !== 'enabled') {
			return;
		}
		const serviceNames = service ? [service.serviceName] : undefined;
		const release = actionTracker.acquire({
			kind: operation,
			projectId: project.id,
			serviceId: service?.id
		});
		if (!release) return;

		try {
			const actionPath = actionComposePath(project, service);
			if (!actionPath) {
				throw new Error(`No compose file path available for ${service?.serviceName ?? project.name}.`);
			}

			const apply = isUnpause ? unpauseServices : pauseServices;
			await apply(uiState, actionTarget(project, actionPath), serviceNames);
			const message = `${isUnpause ? 'Resumed' : 'Paused'} ${service?.serviceName ?? project.name}.`;
			// A mixed project can still have exited containers after pause or resume.
			await syncAfterAction(project, message);
			setConnectionState('connected', message);
		} catch (error) {
			const message = errorMessage(
				error,
				`Failed to ${isUnpause ? 'resume' : 'pause'} ${service?.serviceName ?? project.name}.`
			);
			reportActionError(project, isUnpause ? 'Resume failed' : 'Pause failed', message);
		} finally {
			release();
			void refreshBuildState();
		}
	}

	async function handleWatchingToggle(project = selectedProject, service?: ComposeService) {
		if (!project || !uiState || actionPending(project, service)) {
			return;
		}

		const watchAction = actionsFor(project, service).watch;
		if (watchAction.kind === 'blocked') {
			return;
		}
		const nextWatching = watchAction.kind === 'start';
		const serviceNames = service ? [service.serviceName] : undefined;
		const release = actionTracker.acquire({
			kind: 'watching',
			projectId: project.id,
			serviceId: service?.id
		});
		if (!release) return;

		try {
			const actionPath = actionComposePath(project, service);
			if (nextWatching && !actionPath) {
				throw new Error(`No compose file path available for ${service?.serviceName ?? project.name}.`);
			}

			if (nextWatching) {
				const startResult = await startProject(uiState, {
					project: project.name,
					path: actionPath,
					watch: true,
					services: serviceNames
				});
				registerStartedBuild(project, startResult, service);
				appendLog(project.id, 'ok', `Started ${service?.serviceName ?? project.name} with watch mode.`);
			} else {
				await stopProjectWatch(uiState, project, serviceNames);
				appendLog(
					project.id,
					'info',
					service
						? `Stopped watching ${service.serviceName} in ${project.name}.`
						: `Stopped watching ${project.name}.`
				);
			}

			await refresh({ silent: true });

			if (nextWatching) {
				await settleProjectServices(project.id, 'running', serviceNames);
				setWatchBuildStatus(project.id, 'succeeded');
			}

			setConnectionState(
				'connected',
				`${nextWatching ? 'Watching' : 'Stopped watching'} ${service?.serviceName ?? project.name}.`
			);
		} catch (error) {
			const message = errorMessage(
				error,
				`${nextWatching ? 'Failed to start watching' : 'Failed to stop watching'} ${service?.serviceName ?? project.name}.`
			);
			reportActionError(project, nextWatching ? 'Watch failed' : 'Watch stop failed', message);
		} finally {
			release();
			void refreshBuildState();
		}
	}

	function handleProjectSelect(projectId: string) {
		diskPageOpen = false;
		contextMenu = null;
		selectProject(projectId);
		openMainView();
	}

	function handleContainerSelect(projectId: string, serviceId: string) {
		diskPageOpen = false;
		contextMenu = null;
		selectContainer(projectId, serviceId);
		openMainView();
	}

	function isPrimaryMouse(event: MouseEvent) {
		return event.button === 0 && !event.ctrlKey;
	}

	function toggleProject(projectId: string) {
		contextMenu = null;
		setProjectExpanded(projectId, !expandedProjectIds.has(projectId));
	}

	function toggleGroup(name: string) {
		contextMenu = null;
		if (!collapsedGroups.delete(name)) collapsedGroups.add(name);
	}

	function closeContextMenu() {
		contextMenu = null;
	}

	function buildProjectContextMenuItems(project: ComposeProject): ContextMenuItem[] {
		const actions = actionsFor(project);
		const items: ContextMenuItem[] = [];

		if (actions.start.kind === 'enabled') {
			items.push({
				label: 'Start',
				action: () => void handleStart(project)
			});
		}

		if (actions.stop.kind === 'enabled') {
			items.push({
				label: actions.stop.label === `Stop ${project.name}` ? 'Stop' : actions.stop.label,
				action: () => void handleStop(project)
			});

			if (actions.restart.kind === 'enabled') {
				items.push({
					label: 'Restart',
					action: () => void handleRestart(project)
				});
			}
		}

		if (actions.pause.kind === 'enabled') {
			items.push({
				label: 'Pause',
				action: () => void handlePause('pause', project)
			});
		}

		if (actions.unpause.kind === 'enabled') {
			items.push({
				label: 'Unpause',
				action: () => void handlePause('unpause', project)
			});
		}

		if (actions.watch.kind !== 'blocked') {
			items.push({
				label: actions.watch.kind === 'start' ? 'Start watching' : actions.watch.label,
				action: () => void handleWatchingToggle(project)
			});
		}

		if (actions.startWithoutRebuild.kind === 'enabled') {
			items.push({
				label: 'Start without rebuilding',
				action: () => void handleStartWithoutRebuild(project)
			});
		}

		items.push({
			label: 'Remove',
			action: () => void handleRemove(project),
			danger: true
		});

		return items;
	}

	function buildServiceContextMenuItems(
		project: ComposeProject,
		service: ComposeService
	): ContextMenuItem[] {
		const actions = actionsFor(project, service);
		const items: ContextMenuItem[] = [];

		if (actions.start.kind === 'enabled') {
			items.push({
				label: 'Start',
				action: () => void handleStart(project, service)
			});
		}

		if (actions.stop.kind === 'enabled') {
			items.push({
				label: actions.stop.label === `Stop ${service.serviceName}` ? 'Stop' : actions.stop.label,
				action: () => void handleStop(project, service)
			});

			if (actions.restart.kind === 'enabled') {
				items.push({
					label: 'Restart',
					action: () => void handleRestart(project, service)
				});
			}
		}

		if (actions.pause.kind === 'enabled') {
			items.push({
				label: 'Pause',
				action: () => void handlePause('pause', project, service)
			});
		}

		if (actions.unpause.kind === 'enabled') {
			items.push({
				label: 'Unpause',
				action: () => void handlePause('unpause', project, service)
			});
		}

		if (actions.watch.kind === 'start') {
			items.push({
				label: 'Start watching',
				action: () => void handleWatchingToggle(project, service)
			});
		} else if (actions.watch.kind === 'stop') {
			items.push({
				label: 'Stop watching',
				action: () => void handleWatchingToggle(project, service)
			});
		}

		if (actions.startWithoutRebuild.kind === 'enabled') {
			items.push({
				label: 'Start without rebuilding',
				action: () => void handleStartWithoutRebuild(project, service)
			});
		}

		items.push({
			label: 'Remove',
			action: () => void handleRemove(project, service),
			danger: true
		});

		return items;
	}

	function openProjectContextMenu(event: MouseEvent, project: ComposeProject) {
		event.preventDefault();
		const items = buildProjectContextMenuItems(project);

		contextMenu = items.length
			? {
					x: event.clientX,
					y: event.clientY,
					items
				}
			: null;
	}

	function openServiceContextMenu(
		event: MouseEvent,
		project: ComposeProject,
		service: ComposeService
	) {
		event.preventDefault();
		const items = buildServiceContextMenuItems(project, service);

		contextMenu = items.length
			? {
					x: event.clientX,
					y: event.clientY,
					items
				}
			: null;
	}
</script>

<svelte:head>
	<title>Servers - Compose Control</title>
	<meta
		name="description"
		content="Minimal Docker Compose control surface with a compact extension-style shell."
	/>
</svelte:head>

<svelte:window onkeydown={handleGlobalKeydown} />

<div class="workspace" class:main-view-open={mainViewOpen || diskPageOpen} style={`--sidebar-width:${sidebarWidth}px;`}>
	<aside class="sidebar">
		<div class="sidebar-controls">
			<label class="sort-menu">
				<Icon name="sort" size={13} />
				<select
					value={uiState?.sortBy ?? 'status'}
					onchange={(event) =>
						updateUiState({
							sortBy: (event.currentTarget as HTMLSelectElement).value as UiState['sortBy']
						})}
					aria-label="Sort projects"
				>
					<option value="status">by status!</option>
					<option value="name">by project name</option>
					<option value="path">by compose path</option>
				</select>
			</label>

			<div class:collapsed={!searchOpen} class="search">
				<button
					class="search-trigger"
					type="button"
					aria-label={searchOpen ? 'Focus project filter' : 'Open project filter'}
					onmousedown={(event) => void openSearch(event)}
				>
					<Icon name="search" size={13} />
				</button>
				<input
					bind:this={searchInput}
					type="text"
					value={uiState?.filter ?? ''}
					oninput={(event) =>
						updateUiState({ filter: (event.currentTarget as HTMLInputElement).value })}
					onblur={collapseSearch}
					onkeydown={(event) => {
						if (event.key === 'Escape' && !hasFilter) {
							searchInput?.blur();
						}
					}}
					placeholder="Filter projects"
					aria-label="Filter projects"
				/>
			</div>

			<span class="tooltip-anchor desktop-refresh" data-tooltip="Refresh projects">
				<button
					class="refresh-button"
					type="button"
					aria-label="Refresh projects"
					onmousedown={handleManualRefresh}
					disabled={refreshing}
				>
					<Icon name="refresh" size={13} spinning={refreshing} />
				</button>
			</span>
			<div class="mobile-monitor">
				<ResourceMonitor
					groups={monitoringGroups()}
					{refreshing}
					connectionStatus={uiState?.status ?? 'connecting'}
					connectionDetail={uiState?.statusDetail ?? ''}
					{autoRefreshPaused}
					onrefresh={handleManualRefresh}
					ontoggleAutoRefresh={toggleAutoRefresh}
				/>
			</div>
		</div>

		<div class="mobile-shell-link">
			<ShellLink config={uiState} target={{ kind: 'vm' }} label="Open VM shell" />
		</div>
		<div class="tree" role="tree" aria-label="Compose projects">
			{#if visibleProjects.length}
				{#snippet projectRow(project: ComposeProject, relativePath: string, grouped: boolean)}
					{@const firstRunningService = projectFirstRunningService(project)}
					{@const projectActions = actionsFor(project)}
					{@const projectWatch = projectActions.watch}
					<div class="project-group" class:grouped>
						<div
							class:selected={selectedProject?.id === project.id && !selectedContainerId}
							class="project-row"
							role="treeitem"
							tabindex="-1"
							aria-selected={selectedProject?.id === project.id}
							oncontextmenu={(event) => openProjectContextMenu(event, project)}
						>
							<button
								class="toggle"
								type="button"
								aria-label={expandedProjectIds.has(project.id) ? `Collapse ${project.name}` : `Expand ${project.name}`}
								aria-pressed={expandedProjectIds.has(project.id)}
								onmousedown={(event) => {
									if (!isPrimaryMouse(event)) return;
									toggleProject(project.id);
								}}
							>
								<Icon name="chevron" size={13} rotated={expandedProjectIds.has(project.id)} />
							</button>

							<button
								class="project-button row-tooltip-trigger"
								type="button"
								onclick={(event) => {
									if (!isPrimaryMouse(event)) return;
									handleProjectSelect(project.id);
								}}
							>
								<span class="project-label">
									<span class="project-copy">
										<span class="project-name">
											<Icon
												name={projectStartButtonSpinning(project)
													? 'refresh'
													: latestBuildFailure(builds, project) || project.configError || project.servicesError
														? 'warning'
														: 'container'}
												size={14}
												class={projectIconTone(project)}
												spinning={projectStartButtonSpinning(project)}
											/>
											{#if project.checkoutKind}
												<span class="checkout-kind" role="img" aria-label={checkoutLabels[project.checkoutKind]}>
													<Icon name={project.checkoutKind} size={13} />
												</span>
											{/if}
											<span class="project-name-text">{project.name}</span>
										</span>
										{#if shouldShowProjectRowStatus(project)}
											<span class="project-status">{projectPendingStatusLabel(project) || projectRowStatusLabel(project)}</span>
										{/if}
									</span>
									{#if relativePath}
										<span class="project-location" title={relativePath}>{relativePath}</span>
									{/if}
								</span>
								<span class="project-meta">
									{#if project.watching}
										<span class="project-watch-indicator" aria-label="Watching">
											<Icon name="eye" size={12} />
										</span>
									{/if}
									{project.containerCount > 0 ? project.containerCount : ''}
								</span>
							</button>
							<span class="row-tooltip-bubble" aria-hidden="true">{projectRowTooltipText(project)}</span>

							<div class="row-actions">
								{#if firstRunningService}
									{@const serviceLink = composeServiceLink(firstRunningService)}
									{#if serviceLink.url}
										<span class="tooltip-anchor" data-tooltip={`Open ${serviceLink.url}`}>
											<a
												class="overlay-button service-link"
												href={serviceLink.url}
												target="_blank"
												rel="external noreferrer"
												aria-label={`Open ${firstRunningService.serviceName} in browser`}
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
								{#if projectActions.primary.kind !== 'hidden'}
									<span
										class="tooltip-anchor"
										data-tooltip={projectActions.primary.label}
									>
										<button
											class="overlay-button"
											type="button"
											aria-label={projectActions.primary.label}
											onmousedown={(event) => {
												if (!isPrimaryMouse(event)) return;
												handleStartStopToggle(project);
											}}
											disabled={projectActions.primary.kind !== 'enabled' ||
												(projectActions.primary.operation === 'stop'
													? actionPending(project)
													: startActionDisabled(project))}
										>
											<Icon
												name={actionActive('stop', project)
													? 'refresh'
													: projectActions.primary.operation === 'stop'
														? 'stop'
														: 'play'}
												size={13}
												spinning={actionActive('stop', project)}
											/>
										</button>
									</span>
								{/if}

								{#if projectActions.restart.kind !== 'hidden'}
									<span
										class="tooltip-anchor"
										data-tooltip={projectActions.restart.label}
									>
										<button
											class="overlay-button"
											type="button"
											aria-label={projectActions.restart.label}
											onmousedown={(event) => {
												if (!isPrimaryMouse(event)) return;
												handleRestart(project);
											}}
											disabled={actionPending(project) || projectActions.restart.kind !== 'enabled'}
										>
											<Icon
												name="refresh"
												size={13}
												spinning={actionActive('restart', project)}
											/>
										</button>
									</span>
								{/if}

								{#if projectActions.unpause.kind !== 'hidden'}
									<span
										class="tooltip-anchor"
										data-tooltip={projectActions.unpause.label}
									>
										<button
											class="overlay-button"
											type="button"
											aria-label={projectActions.unpause.label}
											onmousedown={(event) => {
												if (!isPrimaryMouse(event)) return;
												handlePause('unpause', project);
											}}
											disabled={projectActions.unpause.kind !== 'enabled' || startActionDisabled(project)}
										>
											<Icon name="play" size={13} />
										</button>
									</span>
								{/if}

								<span class="tooltip-anchor" data-tooltip={projectWatch.label}>
									<button
										class="overlay-button"
										type="button"
										aria-label={projectWatch.label}
										onmousedown={(event) => {
											if (!isPrimaryMouse(event)) return;
											handleWatchingToggle(project);
										}}
										disabled={projectWatch.kind === 'blocked' || actionPending(project)}
									>
										<Icon
											name={actionActive('watching', project)
												? 'refresh'
												: projectWatch.kind === 'stop'
													? 'eye-off'
													: 'eye'}
											size={13}
											spinning={actionActive('watching', project)}
										/>
									</button>
								</span>
							</div>
						</div>

						{#if expandedProjectIds.has(project.id)}
							<ProjectServicesList
								{project}
								shellConfig={uiState}
								{selectedContainerId}
								{activeActions}
								{builds}
								sortBy={uiState?.sortBy ?? 'status'}
								refreshEpoch={serviceQueryEpoch}
								onContainerSelect={handleContainerSelect}
								onStartStop={handleStartStopToggle}
								onRestart={handleRestart}
								onOpenContextMenu={openServiceContextMenu}
								onUnpause={(project, service) => handlePause('unpause', project, service)}
								onWatchingToggle={handleWatchingToggle}
							/>
						{/if}
					</div>
				{/snippet}
				{#each sections as section (section.name ? `group:${section.name}` : section.rows[0].project.id)}
					{@const name = section.name}
					{@const expanded = section.expanded}
					{#if name}
						<button
							class="group-heading"
							type="button"
							disabled={hasFilter}
							aria-expanded={expanded}
							onmousedown={(event) => {
								if (isPrimaryMouse(event)) toggleGroup(name);
							}}
							onclick={(event) => {
								if (event.detail === 0) toggleGroup(name);
							}}
						>
							<Icon name="chevron" size={13} rotated={expanded} />
							<span class="project-name-text">{name}</span>
							<span class="group-count">{section.rows.length}</span>
						</button>
					{/if}
					{#if expanded}
						{#each section.rows as row (row.project.id)}
							{@render projectRow(row.project, row.path, Boolean(name))}
						{/each}
					{/if}
				{/each}
			{:else}
				<div class="sidebar-empty">No Compose projects available.</div>
			{/if}
		</div>
	</aside>

	<button
		class="sidebar-resizer"
		type="button"
		aria-label="Resize sidebar"
		onmousedown={startSidebarResize}
	></button>

	<main class="panel">
		<header class="panel-header">
			<div class="panel-heading">
				<button
					id="main-back-button"
					class="main-back-button"
					type="button"
					aria-label="Back to projects"
					onclick={backToProjects}
				>
					<span class="back-chevron"><Icon name="chevron" size={16} /></span>
					<span>Back</span>
				</button>
				<h2>{diskPageOpen ? 'VM storage' : selectedProject?.name ?? 'Compose Projects'}</h2>
			</div>
			{#if !diskPageOpen && selectedProject}
				{@const firstRunningService = projectFirstRunningService(selectedProject)}
				{@const selectedProjectActions = actionsFor(selectedProject)}
				{@const selectedProjectWatch = selectedProjectActions.watch}
				<div class="panel-project-actions" aria-label={`Actions for ${selectedProject.name}`}>
					{#if firstRunningService}
						{@const serviceLink = composeServiceLink(firstRunningService)}
						{#if serviceLink.url}
							<span class="tooltip-anchor" data-tooltip={`Open ${serviceLink.url}`}>
								<a
									class="main-action-button"
									href={serviceLink.url}
									target="_blank"
									rel="external noreferrer"
									aria-label={`Open ${firstRunningService.serviceName} in browser`}
								>
									<Icon name="link" size={13} />
								</a>
							</span>
						{:else if serviceLink.unsupportedReason}
							<span class="tooltip-anchor" data-tooltip={serviceLink.unsupportedReason}>
								<button
									class="main-action-button"
									type="button"
									disabled
									aria-label={serviceLink.unsupportedReason}
								>
									<Icon name="link" size={13} />
								</button>
							</span>
						{/if}
					{/if}
					{#if selectedProjectActions.primary.kind !== 'hidden'}
						<span
							class="tooltip-anchor"
							data-tooltip={selectedProjectActions.primary.label}
						>
							<button
								class="main-action-button"
								type="button"
								aria-label={selectedProjectActions.primary.label}
								onclick={() => void handleStartStopToggle(selectedProject)}
								disabled={selectedProjectActions.primary.kind !== 'enabled' ||
									(selectedProjectActions.primary.operation === 'stop'
										? actionPending(selectedProject)
										: startActionDisabled(selectedProject))}
							>
								<Icon
									name={actionActive('stop', selectedProject)
										? 'refresh'
										: selectedProjectActions.primary.operation === 'stop'
											? 'stop'
											: 'play'}
									size={13}
									spinning={actionActive('stop', selectedProject)}
								/>
							</button>
						</span>
					{/if}
					{#if selectedProjectActions.restart.kind !== 'hidden'}
						<span
							class="tooltip-anchor"
							data-tooltip={selectedProjectActions.restart.label}
						>
							<button
								class="main-action-button"
								type="button"
								aria-label={selectedProjectActions.restart.label}
								onclick={() => void handleRestart(selectedProject)}
								disabled={actionPending(selectedProject) || selectedProjectActions.restart.kind !== 'enabled'}
							>
								<Icon
									name="refresh"
									size={13}
									spinning={actionActive('restart', selectedProject)}
								/>
							</button>
						</span>
					{/if}
					{#if selectedProjectActions.unpause.kind !== 'hidden'}
						<span
							class="tooltip-anchor"
							data-tooltip={selectedProjectActions.unpause.label}
						>
							<button
								class="main-action-button"
								type="button"
								aria-label={selectedProjectActions.unpause.label}
								onclick={() => void handlePause('unpause', selectedProject)}
								disabled={selectedProjectActions.unpause.kind !== 'enabled' || startActionDisabled(selectedProject)}
							>
								<Icon name="play" size={13} />
							</button>
						</span>
					{/if}
					<span class="tooltip-anchor" data-tooltip={selectedProjectWatch.label}>
						<button
							class="main-action-button"
							type="button"
							aria-label={selectedProjectWatch.label}
							onclick={() => void handleWatchingToggle(selectedProject)}
							disabled={selectedProjectWatch.kind === 'blocked' || actionPending(selectedProject)}
						>
							<Icon
								name={actionActive('watching', selectedProject)
									? 'refresh'
									: selectedProjectWatch.kind === 'stop'
										? 'eye-off'
										: 'eye'}
								size={13}
								spinning={actionActive('watching', selectedProject)}
							/>
						</button>
					</span>
				</div>
			{/if}
			<div class="panel-header-controls">
				<ShellLink config={uiState} target={{ kind: 'vm' }} label="Open VM shell" />
				<ResourceMonitor
					groups={monitoringGroups()}
					{refreshing}
					connectionStatus={uiState?.status ?? 'connecting'}
					connectionDetail={uiState?.statusDetail ?? ''}
					{autoRefreshPaused}
					onrefresh={handleManualRefresh}
					ontoggleAutoRefresh={toggleAutoRefresh}
				/>
			</div>
		</header>
		<RuntimeMemoryWarning runtime={runtimeStatus} />
		<RuntimeCachePressureWarning warning={runtimeStatus?.cachePressureWarning} />

		{#if diskPageOpen}
			<DiskUsagePage ui={uiState} runtime={runtimeStatus} onclose={closeDiskUsage} />
		{:else}
		<div class="content-grid">
			<section class="card summary-card">
				<div class="card-header">
					<p class="eyebrow">Project</p>
					<div class="pill-row">
						<span class={`pill ${projectDisplayChipClass(selectedProject)}`}>
							{projectDisplayStatusLabel(selectedProject)}
						</span>
						<span class:active-pill={selectedProject?.watching} class="pill">
							{#if selectedProject?.watching}
								{selectedProject.watchingServices.length > 0
									? `Watching (${selectedProject.watchingServices.length})`
									: 'Watching'}
							{:else}
								Not Watching
							{/if}
						</span>
					</div>
				</div>

				{#if selectedProject?.servicesError}
					<div class="project-config-error" role="alert">
						<strong>Services unavailable</strong>
						<pre>{selectedProject.servicesError}</pre>
					</div>
				{/if}

				{#if selectedProject?.configError}
					<div class="project-config-error" role="alert">
						<strong>{selectedProject.containersOnly ? 'Existing containers only' : 'Compose configuration failed to load'}</strong>
						<pre>{selectedProject.configError}</pre>
					</div>
				{/if}

				{#if selectedProject && !selectedProject.containersOnly && composeFilePaths(selectedProject).length}
					<div class="config-list">
						{#each composeFilePaths(selectedProject) as filePath (`${selectedProject.id}:${filePath}`)}
							{@const panel = composePanelState(selectedProject.id, filePath)}
							<div class="config-item">
								<div class="config-path-row">
									<button
										class="config-button"
										type="button"
										aria-label={`Toggle configuration for ${filePath}`}
										aria-expanded={panel.open}
										onmousedown={(event) => {
											if (!isPrimaryMouse(event)) return;
											void toggleComposeConfig(selectedProject, filePath);
										}}
									>
										<span class="config-chevron">
											<Icon name="chevron" size={12} rotated={panel.open} />
										</span>
									</button>
									<span class="config-path">{filePath}</span>
								</div>

								{#if panel.open}
									<div class="config-output">
										{#if panel.loading}
											<div class="config-output-state">
												<Icon name="refresh" size={13} spinning={true} />
												Loading parsed config…
											</div>
										{:else if panel.error}
											<div class="config-output-state">{panel.error}</div>
										{:else}
											<pre>{panel.content}</pre>
										{/if}
									</div>
								{/if}
							</div>
						{/each}
					</div>
				{/if}
			</section>

			<section class="card container-card">
				<div class="card-header card-header-compact">
					<p class="eyebrow">Containers</p>
				</div>

				{#if selectedProject && selectedServices.length}
					<div class="compact-list">
						{#each selectedServices as service (service.id)}
							{@const errorCount = serviceLogErrorCount(selectedProject, service)}
							{@const errorsOnly = errorCount > 0 && (serviceLogErrorFilters[serviceLogKey(selectedProject.id, service.id)] ?? false)}
							{@const serviceActions = getServiceActions(selectedProject, service)}
							{@const watchAction = serviceActions.watch}
							<div class="service-log-item">
								<div class="service-log-header">
									<button
										class="compact-row service-log-button"
										type="button"
										aria-pressed={serviceLogOpen(selectedProject, service)}
										onmousedown={(event) => {
											if (!isPrimaryMouse(event)) return;
											toggleServiceLogs(selectedProject, service);
										}}
									>
										<div>
											<div class="row-title">
												<span class="config-chevron">
													<Icon name="chevron" size={12} rotated={serviceLogOpen(selectedProject, service)} />
												</span>
												{service.serviceName}
											</div>
											<div class="row-subtitle">{service.containerName}</div>
										</div>
										<div class="row-tail">
											<span class={`state-chip ${serviceDisplayChipClass(selectedProject, service)}`}>
												{serviceDisplayStateLabel(selectedProject, service)}
											</span>
											<span>{serviceDisplayStatusText(selectedProject, service)}</span>
											{#if service.health && !servicePendingStatusLabel(selectedProject, service)}
												<span class="health-tag">({service.health})</span>
											{/if}
										</div>
									</button>

									<div class="service-overview-actions">
										{#if errorCount > 0}
											<span
												class="tooltip-anchor"
												data-tooltip={errorsOnly ? 'Show all log lines' : 'Show only errors'}
											>
												<button
													class="log-error-filter has-errors"
													type="button"
													aria-label={`Filter ${service.serviceName} logs to errors`}
													aria-pressed={errorsOnly}
													onclick={() => toggleServiceLogErrors(selectedProject, service)}
												>
													<Icon name="warning" size={14} />
													<span>{errorCount}</span>
												</button>
											</span>
										{/if}
										<ShellLink
											config={uiState}
											target={containerShellTarget(selectedProject, service)}
											label={`${shellActionLabel(service.state)} for ${service.serviceName}`}
											compact
										/>
										{#if service.state === 'running'}
											{@const serviceLink = composeServiceLink(service)}
											{#if serviceLink.url}
												<span class="tooltip-anchor" data-tooltip={`Open ${serviceLink.url}`}>
													<a
														class="main-action-button"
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
														class="main-action-button"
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
											data-tooltip={serviceActions.primary.label}
										>
											<button
												class="main-action-button"
												type="button"
												aria-label={serviceActions.primary.label}
												onclick={() => void handleStartStopToggle(selectedProject, service)}
												disabled={serviceActions.primary.kind !== 'enabled' ||
													(serviceActions.primary.operation === 'stop'
														? actionPending(selectedProject, service)
														: Boolean(servicePendingStatusLabel(selectedProject, service)))}
											>
												<Icon
													name={actionActive('stop', selectedProject, service)
														? 'refresh'
														: serviceActions.primary.operation === 'stop'
															? 'stop'
															: 'play'}
													size={13}
													spinning={actionActive('stop', selectedProject, service)}
												/>
											</button>
										</span>
										{#if serviceActions.restart.kind !== 'hidden'}
											<span
												class="tooltip-anchor"
												data-tooltip={serviceActions.restart.label}
											>
												<button
													class="main-action-button"
													type="button"
													aria-label={serviceActions.restart.label}
													onclick={() => void handleRestart(selectedProject, service)}
													disabled={actionPending(selectedProject, service) || serviceActions.restart.kind !== 'enabled'}
												>
													<Icon
														name="refresh"
														size={13}
														spinning={actionActive('restart', selectedProject, service)}
													/>
												</button>
											</span>
										{/if}
										{#if serviceActions.unpause.kind !== 'hidden'}
											<span
												class="tooltip-anchor"
												data-tooltip={serviceActions.unpause.label}
											>
												<button
													class="main-action-button"
													type="button"
													aria-label={serviceActions.unpause.label}
													onclick={() => void handlePause('unpause', selectedProject, service)}
													disabled={serviceActions.unpause.kind !== 'enabled' ||
														Boolean(servicePendingStatusLabel(selectedProject, service))}
												>
													<Icon name="play" size={13} />
												</button>
											</span>
										{/if}
										<span class="tooltip-anchor" data-tooltip={watchAction.label}>
											<button
												class="main-action-button"
												type="button"
												aria-label={watchAction.label}
												onclick={() => void handleWatchingToggle(selectedProject, service)}
												disabled={actionPending(selectedProject, service) || watchAction.kind === 'blocked'}
											>
												<Icon
													name={actionActive('watching', selectedProject, service)
														? 'refresh'
														: watchAction.kind === 'stop'
															? 'eye-off'
															: 'eye'}
													size={13}
													spinning={actionActive('watching', selectedProject, service)}
												/>
											</button>
										</span>
									</div>
								</div>

								{#if serviceLogOpen(selectedProject, service)}
									{@const canStreamLogs = serviceCanStreamLogs(service, builds, activeActions)}
									{@const pendingLogMessage = serviceLogPendingMessage(service, builds, activeActions)}
									{#if canStreamLogs && serviceLogStreamErrors[serviceLogKey(selectedProject.id, service.id)]}
										<div class="config-output-state output-error" role="status">
											{serviceLogStreamErrors[serviceLogKey(selectedProject.id, service.id)]}
										</div>
									{/if}
									{@const entries = serviceLogsFor(selectedProject, service)}
									{@const visibleEntries = errorsOnly ? entries.filter((entry) => entry.isError) : entries}
									<div class="service-log-output">
										{#if visibleEntries.length}
											<div class="service-log-list" use:keepOutputPinned>
												{#each visibleEntries as entry (entry.id)}
													<div
														class:command-log-row={entry.isCommand}
														class:error-log-row={entry.isError}
														class="service-log-row"
													>
														<span class="log-time">{entry.time}</span>
														<span class="build-stream-source">{entry.source}</span>
														{#if entry.isCommand && entry.commandStatus && entry.commandStatus !== 'running'}
															<span
																class={`command-status command-status-${entry.commandStatus}`}
																aria-label={entry.commandStatus === 'succeeded' ? 'Command succeeded' : 'Command failed'}
															>
																{entry.commandStatus === 'succeeded' ? '✓' : '!'}
															</span>
														{/if}
														<span class="log-message">{entry.message}</span>
													</div>
												{/each}
											</div>
										{:else}
											<div class="config-output-state">
												{pendingLogMessage || (errorsOnly ? 'No error log lines.' : 'Waiting for logs…')}
											</div>
										{/if}
										<form
											class="command-form"
											onsubmit={(event) => {
												event.preventDefault();
												void runServiceCommand(selectedProject, service);
											}}
										>
											<input
												type="text"
												value={serviceCommandValue(selectedProject, service)}
												oninput={(event) =>
													setServiceCommandValue(selectedProject, service, event.currentTarget.value)}
												placeholder="Run shell command"
												aria-label={`Run command in ${service.serviceName}`}
											/>
											<button
												type="button"
												disabled={!entries.length}
												onmousedown={(event) => {
													if (!isPrimaryMouse(event)) return;
													clearServiceLogs(selectedProject, service);
												}}
											>
												Clear
											</button>
											<button
												type="submit"
												disabled={!serviceCommandValue(selectedProject, service).trim() || serviceCommandBusy[serviceLogKey(selectedProject.id, service.id)]}
											>
												{serviceCommandBusy[serviceLogKey(selectedProject.id, service.id)] ? 'Starting' : 'Run'}
											</button>
										</form>
									</div>
								{/if}
							</div>
						{/each}
					</div>
				{:else}
					<div class="empty-state">
						{selectedProject && expandedProjectIds.has(selectedProject.id)
							? 'No containers returned by /ps for this project.'
							: 'Open a project to load its containers.'}
					</div>
				{/if}
			</section>

			<section class="card process-card">
				<div class="card-header card-header-compact">
					<p class="eyebrow">Processes</p>
				</div>

				{#if topLoading}
					<div class="empty-state">Loading processes…</div>
				{:else if topError && !(selectedProject && projectHasRunningBuild(selectedProject, builds)) && !(selectedServices.length && selectedServices.every((service) => service.state === 'uncreated'))}
					<div class="empty-state">Failed to load processes: {topError}</div>
				{:else if visibleProcessSnapshots.length}
					<div class="process-list">
						{#each visibleProcessSnapshots as entry (entry.id)}
							<div class="process-group">
								<button
									class="process-heading"
									type="button"
									aria-pressed={processPanelOpen(entry.id)}
									onmousedown={(event) => {
										if (!isPrimaryMouse(event)) return;
										toggleProcessPanel(entry.id);
									}}
								>
									<div class="tooltip-anchor" data-tooltip={entry.containerName}>
										<div class="row-title">
											<span class="config-chevron">
												<Icon name="chevron" size={12} rotated={processPanelOpen(entry.id)} />
											</span>
											{entry.serviceName}
										</div>
									</div>
									<div class="row-tail">
										<span class="process-replica">
											{entry.processes.length} {entry.processes.length === 1 ? 'process' : 'processes'}
										</span>
										{#if entry.replica}
											<span class="process-replica">#{entry.replica}</span>
										{/if}
									</div>
								</button>

								{#if processPanelOpen(entry.id)}
									<div class="process-cards">
										{#each entry.processes as process, index (`${entry.id}-${index}`)}
											{@const command = processCommand(entry, process)}
											<div class="process-item">
												{#if command}
													<div class="command-card">
														<div class="command-line">
															<span class="command-name">{command.commandName}</span>
															{#if command.argString}
																<span class="command-inline-args">{command.argString}</span>
															{/if}
														</div>

														<div class="process-actions">
															{#if command.commandPath}
																<div class="command-path" data-tooltip={command.commandPath}>
																	{command.commandPath}
																</div>
															{/if}
															{#if selectedProject && processPid(entry, process)}
																<button
																	class="process-kill-button"
																	type="button"
																	onmousedown={(event) => {
																		if (!isPrimaryMouse(event)) return;
																		void killProcess(selectedProject, entry, process, false);
																	}}
																>
																	Kill
																</button>
																<button
																	class="process-kill-button danger-kill"
																	type="button"
																	onmousedown={(event) => {
																		if (!isPrimaryMouse(event)) return;
																		void killProcess(selectedProject, entry, process, true);
																	}}
																>
																	Hard kill
																</button>
															{/if}
														</div>
													</div>
												{/if}

												<div class="process-meta">
													{#each processFields(entry, process) as field (field.label)}
														<div class="process-meta-item">
															<span class="process-meta-label">{field.label}</span>
															<strong>{field.value}</strong>
														</div>
													{/each}
												</div>
											</div>
										{/each}
									</div>
								{/if}
							</div>
						{/each}
					</div>
				{:else}
					<div class="empty-state">
						{selectedContainer
							? 'No processes returned for the selected container.'
							: 'No processes returned for this project.'}
					</div>
				{/if}
			</section>

			<section class="card build-card">
				<div class="card-header card-header-compact">
					<p class="eyebrow">Build</p>
				</div>

				{#if buildHistoryError}
					<div class="config-output-state output-error" role="alert">
						{buildHistoryError}
						<button type="button" onclick={() => void refreshBuildState()}>Retry</button>
					</div>
				{/if}

				{#if selectedProjectBuilds.length}
					<div class="build-list">
						{#each selectedProjectBuilds as build (build.id)}
							{@const entries = buildStreamEntriesForBuild(build.id)}
							{@const errorEntries = entries.filter((entry) => isErrorLogLine(entry.stream, entry.message))}
							{@const errorsOnly = errorEntries.length > 0 && (buildErrorFilters[build.id] ?? false)}
							{@const visibleEntries = errorsOnly ? errorEntries : entries}
							<div class="build-item" id={`build-${build.id}`}>
								<div class="build-log-header">
									<button
										class="build-button"
										type="button"
										aria-expanded={buildPanelOpen(build.id)}
										onclick={() => toggleBuildPanel(build.id)}
									>
										<span class="build-copy">
											<span class="row-title single-line-title">
												<span class="config-chevron">
													<Icon name="chevron" size={12} rotated={buildPanelOpen(build.id)} />
												</span>
												<MiddleEllipsis text={buildRowTitle(build)} />
												{#if build.status === 'running'}
													<Icon name="refresh" size={12} spinning={true} />
												{/if}
											</span>
										</span>
										<span class="row-tail">
											<span class={`state-chip ${buildStateChipClass(build)}`}>
												{buildStatusLabel(build)}
											</span>
											<span>{formatBuildTime(build.finishedAt ?? build.startedAt)}</span>
										</span>
									</button>
									{#if errorEntries.length > 0}
										<span
											class="tooltip-anchor"
											data-tooltip={errorsOnly ? 'Show all build lines' : 'Show only errors'}
										>
											<button
												class="log-error-filter has-errors"
												type="button"
												aria-label={`Filter ${buildRowTitle(build)} output to errors`}
												aria-pressed={errorsOnly}
												onclick={() => toggleBuildErrors(build.id)}
											>
												<Icon name="warning" size={14} />
												<span>{errorEntries.length}</span>
											</button>
										</span>
									{/if}
								</div>

								{#if buildPanelOpen(build.id)}
									<div class="build-output" use:keepOutputPinned>
										{#if buildStreamErrors[build.id]}
											<div class="config-output-state output-error" role="alert">
												{buildStreamErrors[build.id]}
												{#if build.streamUrl}<button
														type="button"
														onclick={() => retryBuildOutput(build)}>Retry output</button
													>{/if}
											</div>
										{/if}
										{#if visibleEntries.length}
											<div class="build-stream-list">
												{#each visibleEntries as entry (entry.id)}
													<div
														class="build-stream-row"
														class:output-error={isErrorLogLine(entry.stream, entry.message)}
													>
														<span class="log-time">{entry.time}</span>
														<span class="build-stream-source">{entry.source}</span>
														<span class="log-message">{entry.message}</span>
													</div>
												{/each}
											</div>
										{:else}
											<div class="config-output-state">
												{errorsOnly ? 'No error build lines.' : build.streamUrl ? 'Loading build output…' : 'Waiting for watch output…'}
											</div>
										{/if}
									</div>
								{/if}
							</div>
						{/each}
					</div>
				{:else}
					<div class="empty-state">No builds yet.</div>
				{/if}
			</section>

			<section class="card log-card">
				<div class="card-header card-header-compact">
					<p class="eyebrow">Project activity</p>
				</div>

				{#if selectedLogs.length}
					<div class="log-list">
						{#each selectedLogs as entry (entry.id)}
							<div class="log-row">
								<span class={`log-level log-${entry.level}`}>{entry.level}</span>
								<span class="log-time">{entry.time}</span>
								<span class="log-message">{entry.message}</span>
							</div>
						{/each}
					</div>
				{:else}
					<div class="empty-state">No activity yet.</div>
				{/if}
			</section>
		</div>
		{/if}
	</main>

	{#if toasts.length}
		<div class="toast-stack" aria-live="assertive" aria-relevant="additions">
			{#each toasts as toast (toast.id)}
				<div class={`toast toast-${toast.level}`} role={toast.level === 'error' ? 'alert' : 'status'}>
					<div class="toast-copy">
						<strong>{toast.title}</strong>
						<span>{toast.message}</span>
					</div>
					<button
						class="toast-dismiss"
						type="button"
						aria-label={`Dismiss ${toast.title}`}
						onmousedown={() => dismissToast(toast.id)}
					>
						X
					</button>
				</div>
			{/each}
		</div>
	{/if}

	{#if contextMenu}
		<button
			class="context-menu-backdrop"
			type="button"
			aria-label="Close context menu"
			onmousedown={closeContextMenu}
			oncontextmenu={closeContextMenu}
		></button>

		<div class="context-menu" style={`left:${contextMenu.x}px;top:${contextMenu.y}px;`}>
			{#each contextMenu.items as item (item.label)}
				<button
					class="context-menu-item"
					class:context-menu-danger={item.danger}
					type="button"
					disabled={item.disabled}
					onmousedown={() => {
						if (item.disabled) {
							return;
						}

						closeContextMenu();
						item.action();
					}}
				>
					{item.label}
				</button>
			{/each}
		</div>
	{/if}
</div>

<style>
	:global(body) {
		min-width: 320px;
	}

	.workspace {
		position: relative;
		display: grid;
		height: 100vh;
		height: 100dvh;
		min-height: 0;
		grid-template-columns:
			clamp(188px, var(--sidebar-width, 22rem), max(188px, calc(100vw - 320px)))
			0.36rem
			minmax(0, 1fr);
		background: var(--app-bg);
		overflow: hidden;
	}

	.sidebar {
		display: flex;
		min-height: 0;
		min-width: 0;
		flex-direction: column;
		container-type: inline-size;
		background: var(--app-bg);
		overflow: hidden;
	}

	.sidebar-resizer {
		position: relative;
		width: 0.36rem;
		padding: 0;
		border: 0;
		background: transparent;
		cursor: col-resize;
	}

	.sidebar-resizer::before {
		content: '';
		position: absolute;
		top: 0;
		bottom: 0;
		left: 0;
		width: 1px;
		background: var(--app-border);
		transition: background-color 120ms ease;
	}

	.sidebar-resizer:hover::before {
		background: var(--app-border-strong);
	}

	.panel-header,
	.card-header {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 1rem;
	}

	h2,
	p {
		margin: 0;
	}

	h2 {
		font-size: 1.05rem;
		font-weight: 600;
	}

	.eyebrow {
		margin-bottom: 0.15rem;
		font-size: 0.68rem;
		font-weight: 600;
		letter-spacing: 0.08em;
		text-transform: uppercase;
		color: var(--app-text-subtle);
	}

	.pill-row {
		display: flex;
		align-items: center;
		gap: 0.45rem;
	}

	.refresh-button,
	.search-trigger,
	.sort-menu select,
	.toggle,
	.project-button,
	.service-log-button,
	.process-heading,
	.overlay-button {
		border: 0;
		background: transparent;
		color: inherit;
		cursor: pointer;
	}

	.refresh-button {
		display: grid;
		height: 1.65rem;
		width: 1.65rem;
		place-items: center;
		border-radius: 0.48rem;
		color: var(--app-text-muted);
	}

	.refresh-button:hover:enabled {
		background: var(--app-control-hover);
		color: var(--app-text);
	}

	.refresh-button:disabled {
		cursor: default;
		opacity: 0.55;
	}

	.sidebar-controls {
		display: grid;
		grid-template-columns: minmax(0, auto) minmax(0, 1fr) auto;
		gap: 0.42rem;
		padding: 0.8rem 0.65rem 0.6rem;
		align-items: center;
	}

	.toggle {
		display: grid;
		height: 1.75rem;
		width: 1.75rem;
		place-items: center;
		border-radius: 0.45rem;
		color: var(--app-text-muted);
	}

	.toggle:hover {
		background: var(--app-control-hover);
		color: var(--app-text);
	}

	.search {
		display: flex;
		align-items: center;
		justify-self: end;
		gap: 0.5rem;
		height: 1.95rem;
		border: 1px solid var(--app-border);
		border-radius: 0.6rem;
		background: var(--app-control);
		width: 100%;
		max-width: 100%;
		padding: 0 0.58rem;
		color: var(--app-text-muted);
		overflow: hidden;
		cursor: text;
		transition:
			width 180ms ease,
			gap 180ms ease,
			padding 180ms ease,
			border-color 180ms ease,
			background-color 180ms ease,
			color 180ms ease;
	}

	.search.collapsed {
		justify-content: center;
		width: 1.65rem;
		gap: 0;
		padding: 0;
		border-color: transparent;
		background: transparent;
		cursor: pointer;
	}

	.search input {
		flex: 1 1 auto;
		width: 100%;
		height: 100%;
		min-height: 0;
		border: 0;
		background: transparent;
		color: var(--app-text);
		padding: 0;
		line-height: 1;
		outline: none;
		font-size: 0.82rem;
		opacity: 1;
		transition:
			width 180ms ease,
			opacity 120ms ease;
	}

	.search.collapsed input {
		width: 0;
		opacity: 0;
		pointer-events: none;
	}

	.search-trigger {
		display: grid;
		height: 1rem;
		width: 0.9rem;
		flex: 0 0 0.9rem;
		place-items: center;
		padding: 0;
		color: inherit;
	}

	.search.collapsed .search-trigger {
		height: 1.65rem;
		width: 1.65rem;
		flex-basis: 1.65rem;
	}

	.sort-menu {
		display: inline-flex;
		min-width: 0;
		align-items: center;
		gap: 0.36rem;
		color: var(--app-text-subtle);
	}

	.sort-menu select {
		min-width: 0;
		max-width: 100%;
		height: 1.95rem;
		border: 1px solid transparent;
		border-radius: 0.6rem;
		background: transparent;
		padding: 0 0.85rem 0 0;
		appearance: none;
		font-size: 0.77rem;
		font-weight: 600;
		line-height: 1;
		color: var(--app-text-muted);
		outline: none;
		overflow: hidden;
		text-overflow: ellipsis;
	}

	.sort-menu select:hover,
	.sort-menu select:focus {
		color: var(--app-text);
	}

	.tree {
		flex: 1;
		min-height: 0;
		overflow-x: hidden;
		overflow-y: auto;
		padding: 0 0.2rem 0.85rem;
	}

	.project-group + .project-group {
		margin-top: 0.1rem;
	}

	.group-heading {
		display: grid;
		cursor: pointer;
		grid-template-columns: 1.8rem minmax(0, 1fr) auto;
		align-items: center;
		width: 100%;
		padding: 0.4rem 0.58rem 0.4rem 0;
		border-radius: 0.5rem;
		color: var(--app-text);
		font-size: 0.82rem;
		font-weight: 600;
		text-align: left;
	}

	.group-heading :global(svg) {
		justify-self: center;
	}

	.group-heading:disabled {
		cursor: default;
	}

	.group-heading:enabled:hover {
		background: var(--app-control-hover);
	}

	.group-count,
	.project-location {
		font-size: 0.72rem;
		font-weight: 400;
		color: var(--app-text-muted);
	}

	.project-group.grouped {
		margin-left: 0.85rem;
		border-left: 1px solid var(--app-border);
	}

	.project-label {
		min-width: 0;
	}

	.project-location {
		display: block;
		margin: 0.12rem 0 0 1.36rem;
		overflow: hidden;
		white-space: nowrap;
		text-overflow: ellipsis;
	}

	.project-row {
		position: relative;
		display: grid;
		grid-template-columns: 1.8rem minmax(0, 1fr);
		align-items: center;
		border-radius: 0.5rem;
		overflow: visible;
	}

	.project-row .toggle {
		height: 1.25rem;
		width: 1.25rem;
		justify-self: center;
		border-radius: 999px;
	}

	.project-row.selected::before {
		content: '';
		position: absolute;
		inset: 0 0 0 calc(1.8rem - 7px);
		border-radius: 0.5rem;
		background: var(--app-control-hover);
		pointer-events: none;
	}

	.toggle,
	.project-button {
		position: relative;
		z-index: 1;
	}

	.project-button {
		display: flex;
		min-width: 0;
		width: 100%;
		align-items: center;
		justify-content: space-between;
		gap: 0.75rem;
		padding: 0.36rem 0.58rem 0.36rem 0;
		text-align: left;
	}

	.project-copy {
		display: flex;
		min-width: 0;
		align-items: center;
		gap: 0.42rem;
		white-space: nowrap;
	}

	.project-name {
		display: inline-flex;
		min-width: 0;
		align-items: center;
		gap: 0.48rem;
		font-size: 0.82rem;
		font-weight: 600;
		color: var(--app-text);
	}

	.project-name-text {
		min-width: 0;
		overflow: hidden;
		text-overflow: ellipsis;
	}

	.checkout-kind {
		display: inline-flex;
		flex: none;
		color: var(--app-text-muted);
	}

	.project-status {
		flex: 1 1 auto;
		min-width: 0;
		overflow: hidden;
		text-overflow: ellipsis;
		line-height: 1;
		font-size: 0.72rem;
		color: var(--app-text-muted);
	}

	:global(.project-icon-uncreated) {
		color: var(--app-text-subtle);
	}

	:global(.project-icon-running) {
		color: #70bc7b;
	}

	:global(.project-icon-paused) {
		color: #7fc4ea;
	}

	:global(.project-icon-warning) {
		color: #c7a45f;
	}

	:global(.project-icon-neutral) {
		color: var(--app-text-muted);
	}

	:global(.project-icon-exited) {
		color: #c76a68;
	}

	.project-meta {
		display: inline-flex;
		align-items: center;
		justify-content: flex-end;
		gap: 0.22rem;
		flex: none;
		margin-left: auto;
		min-width: 1.25rem;
		text-align: right;
		font-size: 0.72rem;
		font-weight: 700;
		color: var(--app-text-subtle);
		transform: translateX(-6px);
	}

	.project-row:hover .project-meta,
	.project-row:focus-within .project-meta {
		visibility: hidden;
	}

	.project-watch-indicator {
		display: inline-flex;
		align-items: center;
		color: #1d9bf0;
	}

	.service-list {
		margin-left: 1.9rem;
		padding: 0.08rem 0 0.28rem 0.68rem;
	}

	.service-row {
		position: relative;
		display: flex;
		gap: 0.58rem;
		padding: 0.24rem 0;
		overflow: visible;
		border-radius: 0.55rem;
	}

	.service-row.selected {
		background: var(--app-control-hover);
		padding-left: 7px;
	}

	.service-button {
		display: flex;
		width: 100%;
		min-width: 0;
		align-items: flex-start;
		gap: 0.58rem;
		padding: 0.02rem 3.9rem 0.02rem 0;
		border: 0;
		background: transparent;
		color: inherit;
		cursor: pointer;
		text-align: left;
	}

	.service-state {
		display: inline-flex;
		padding-top: 0.16rem;
		color: #c66c6b;
	}

	.service-state-running {
		color: #73c37f;
	}

	.service-state-paused {
		color: #c7a45f;
	}

	.service-state-exited {
		color: #c66c6b;
	}

	.service-state-uncreated {
		color: var(--app-text-subtle);
	}

	.service-copy {
		min-width: 0;
		font-size: 0.8rem;
	}

	.service-title,
	.row-title {
		display: flex;
		align-items: center;
		min-width: 0;
		gap: 0.35rem;
		font-weight: 600;
		color: var(--app-text);
	}

	.config-chevron {
		display: inline-grid;
		flex: none;
		width: 1rem;
		height: 1rem;
		place-items: center;
		line-height: 1;
	}

	.config-chevron :global(svg) {
		display: block;
	}

	.service-container,
	.row-subtitle {
		color: var(--app-text-muted);
		font-weight: 500;
	}

	.service-subtitle {
		color: var(--app-text-muted);
	}

	.health-tag {
		color: #7fe39a;
	}

	.row-actions {
		position: absolute;
		top: 50%;
		right: 0.32rem;
		display: inline-flex;
		gap: 0.28rem;
		transform: translateY(-50%);
		opacity: 0;
		pointer-events: none;
		transition: opacity 120ms ease;
		z-index: 3;
	}

	.project-row:hover .row-actions,
	.project-row:focus-within .row-actions {
		opacity: 1;
		pointer-events: auto;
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
	}

	.overlay-button:hover:enabled {
		border-color: var(--app-border-strong);
		background: var(--app-surface-hover);
		color: var(--app-text);
	}

	.overlay-button:disabled {
		cursor: default;
		color: color-mix(in srgb, var(--app-text-muted) 55%, var(--app-surface-raised));
	}

	.service-link {
		text-decoration: none;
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
			opacity 0s linear 320ms,
			transform 0s linear 320ms,
			visibility 0s linear 320ms;
		z-index: 30;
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
		left: 1.8rem;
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
			opacity 0s linear 320ms,
			transform 0s linear 320ms,
			visibility 0s linear 320ms;
	}

	.row-tooltip-trigger:hover + .row-tooltip-bubble {
		opacity: 1;
		visibility: visible;
		transform: translateY(0);
		transition-delay: 650ms, 650ms, 650ms;
	}

	.project-row:has(.row-actions:hover) .row-tooltip-bubble {
		opacity: 0;
		visibility: hidden;
		transform: translateY(-2px);
		transition-delay: 0s, 0s, 0s;
	}

	.tooltip-anchor[data-tooltip]::after,
	[data-tooltip]:not([data-tooltip=''])::after {
		transform: translateY(-2px);
	}

	.context-menu-backdrop {
		position: absolute;
		inset: 0;
		z-index: 20;
		background: transparent;
		border: 0;
		cursor: default;
	}

	.context-menu {
		position: absolute;
		z-index: 21;
		display: flex;
		min-width: 12.5rem;
		flex-direction: column;
		padding: 0.28rem;
		border: 1px solid var(--app-border);
		border-radius: 0.7rem;
		background: var(--app-surface-raised);
		box-shadow: 0 18px 44px rgba(0, 0, 0, 0.42);
	}

	.context-menu-item {
		padding: 0.42rem 0.58rem;
		border: 0;
		border-radius: 0.48rem;
		background: transparent;
		color: var(--app-text);
		font-size: 0.78rem;
		text-align: left;
		cursor: pointer;
	}

	.context-menu-item:hover {
		background: var(--app-control-hover);
		color: var(--app-text);
	}

	.context-menu-danger {
		color: #ffaaa6;
	}

	.context-menu-danger:hover {
		background: rgba(126, 74, 74, 0.22);
		color: #ffc0bf;
	}

	.context-menu-item:disabled {
		cursor: default;
		opacity: 0.42;
	}

	.context-menu-item:disabled:hover {
		background: transparent;
		color: var(--app-text);
	}

	.toast-stack {
		position: absolute;
		right: 1rem;
		top: 1rem;
		z-index: 60;
		display: flex;
		width: min(24rem, calc(100vw - 2rem));
		flex-direction: column;
		gap: 0.5rem;
		pointer-events: none;
	}

	.toast {
		display: flex;
		align-items: flex-start;
		justify-content: space-between;
		gap: 0.8rem;
		border: 1px solid var(--app-border-strong);
		border-radius: 0.75rem;
		background: var(--app-surface-raised);
		padding: 0.72rem 0.78rem;
		box-shadow: 0 18px 42px rgba(0, 0, 0, 0.56);
		pointer-events: auto;
	}

	.toast-error {
		border-color: rgba(226, 91, 91, 0.48);
		background: #120606;
	}

	.toast-copy {
		display: flex;
		min-width: 0;
		flex-direction: column;
		gap: 0.24rem;
	}

	.toast-copy strong {
		color: #ffc0bf;
		font-size: 0.78rem;
	}

	.toast-copy span {
		color: var(--app-text);
		font-size: 0.76rem;
		line-height: 1.35;
		overflow-wrap: anywhere;
	}

	.toast-dismiss {
		flex: none;
		width: 1.35rem;
		height: 1.35rem;
		border: 0;
		border-radius: 0.38rem;
		background: transparent;
		color: var(--app-text-muted);
		font-size: 0.72rem;
		font-weight: 700;
		cursor: pointer;
	}

	.toast-dismiss:hover {
		background: var(--app-control-hover);
		color: var(--app-text);
	}

	.sidebar-empty,
	.service-empty,
	.empty-state {
		display: grid;
		place-items: center;
		border-radius: 0.8rem;
		background: var(--app-control);
		font-size: 0.8rem;
		color: var(--app-text-muted);
	}

	.sidebar-empty {
		margin: 0 0.55rem;
		min-height: 8rem;
	}

	.service-empty {
		margin-right: 0.5rem;
		min-height: 2.3rem;
		font-size: 0.74rem;
	}

	.panel {
		display: flex;
		min-height: 0;
		flex-direction: column;
		padding: 1rem 1rem 1.15rem;
		overflow: hidden;
	}

	.panel-header {
		padding-bottom: 0.95rem;
		border-bottom: 1px solid var(--app-border);
	}

	.panel-heading {
		display: flex;
		min-width: 0;
		flex-direction: column;
		gap: 0.3rem;
	}

	.panel-heading h2 {
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}

	.panel-project-actions {
		display: inline-flex;
		align-items: center;
		gap: 0.35rem;
		flex: none;
	}

	.panel-project-actions .tooltip-anchor[data-tooltip]:hover::after {
		left: 0;
		right: auto;
	}

	.panel-header-controls {
		display: inline-flex;
		align-items: center;
		gap: 0.45rem;
		flex: none;
		margin-left: auto;
	}

	.main-action-button {
		display: inline-grid;
		flex: none;
		height: 1.8rem;
		width: 1.8rem;
		place-items: center;
		padding: 0;
		border: 1px solid var(--app-border);
		border-radius: 0.5rem;
		background: var(--app-control);
		color: var(--app-text-muted);
		text-decoration: none;
		cursor: pointer;
	}

	.main-action-button:hover:not(:disabled),
	.main-action-button:focus-visible {
		border-color: var(--app-border-strong);
		background: var(--app-control-hover);
		color: var(--app-text);
	}

	.main-action-button:disabled {
		cursor: default;
		opacity: 0.45;
	}

	.main-back-button {
		display: none;
		align-items: center;
		gap: 0.25rem;
		min-height: 2.75rem;
		padding: 0 0.5rem;
		border: 0;
		border-radius: 0.5rem;
		background: transparent;
		color: var(--app-text);
		font: inherit;
		cursor: pointer;
	}

	.main-back-button:hover {
		background: var(--app-control-hover);
	}

	.main-back-button:focus-visible {
		outline: 2px solid var(--app-text-muted);
		outline-offset: 2px;
	}

	.back-chevron {
		display: inline-flex;
		transform: rotate(180deg);
	}

	.mobile-monitor { display: none; }
	.mobile-shell-link { display: none; }

	.content-grid {
		display: grid;
		flex: 1;
		min-height: 0;
		min-width: 0;
		grid-template-columns: 1fr;
		grid-auto-rows: min-content;
		grid-template-areas:
			'summary'
			'containers'
			'processes'
			'builds'
			'logs';
		align-content: start;
		gap: 0.9rem;
		margin-top: 0.95rem;
		overflow: auto;
		padding-right: 0.1rem;
	}

	.card {
		display: flex;
		min-height: 0;
		flex-direction: column;
		border: 1px solid var(--app-border);
		border-radius: 0.95rem;
		background: var(--app-surface);
		padding: 0.95rem 1rem;
		box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.02);
	}

	.summary-card .card-header,
	.card-header-compact {
		margin-bottom: 0.9rem;
	}

	.summary-card {
		grid-area: summary;
	}

	.container-card {
		grid-area: containers;
	}

	.log-card {
		grid-area: logs;
		max-height: 33vh;
		overflow: hidden;
	}

	.process-card {
		grid-area: processes;
	}

	.build-card {
		grid-area: builds;
	}

	.pill {
		border-radius: 999px;
		background: var(--app-control-hover);
		padding: 0.28rem 0.56rem;
		font-size: 0.73rem;
		font-weight: 700;
		color: var(--app-text-muted);
	}

	.active-pill,
	.ok-state {
		color: #d4f0da;
		background: rgba(61, 136, 88, 0.18);
	}

	.warn-state {
		color: #f1ddbb;
		background: rgba(164, 126, 67, 0.18);
	}

	.compact-list,
	.config-list,
	.build-list,
	.build-stream-list,
	.log-list {
		display: flex;
		min-height: 0;
		flex-direction: column;
		gap: 0.15rem;
	}

	.log-list {
		overflow: auto;
	}

	.compact-row,
	.build-row,
	.build-stream-row,
	.log-row {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 1rem;
		border-radius: 0.65rem;
		padding: 0.55rem 0.65rem;
		background: var(--app-surface-raised);
	}

	.config-list {
		margin-bottom: 0.65rem;
	}

	.config-item,
	.build-item,
	.service-log-item {
		display: flex;
		flex-direction: column;
		gap: 0.12rem;
	}

	.service-log-header,
	.build-log-header {
		display: flex;
		align-items: center;
		gap: 0.45rem;
		border-radius: 0.65rem;
		padding-right: 0.55rem;
		background: var(--app-surface-raised);
	}

	.log-error-filter {
		display: inline-flex;
		flex: none;
		align-items: center;
		justify-content: center;
		gap: 0.3rem;
		min-width: 2rem;
		height: 2rem;
		padding: 0 0.45rem;
		border: 1px solid var(--app-border);
		border-radius: 0.55rem;
		background: var(--app-control);
		color: var(--app-text-muted);
		font-size: 0.72rem;
		cursor: pointer;
	}

	.log-error-filter.has-errors {
		color: #c76a68;
	}

	.log-error-filter:hover,
	.log-error-filter:focus-visible {
		border-color: var(--app-border-strong);
		background: var(--app-control-hover);
	}

	.log-error-filter[aria-pressed='true'] {
		border-color: #c76a68;
		background: rgba(141, 61, 61, 0.2);
		color: #e8a09e;
	}

	.config-path-row {
		position: relative;
		display: flex;
		align-items: center;
		padding: 0.5rem 0.65rem 0.5rem 2rem;
		border-radius: 0.65rem;
		background: var(--app-surface-raised);
	}

	.config-button {
		position: absolute;
		inset: 0;
		cursor: pointer;
		display: flex;
		align-items: center;
		padding-left: 0.65rem;
		border-radius: inherit;
		color: inherit;
	}

	.config-path {
		position: relative;
		overflow-wrap: anywhere;
		font-weight: 600;
		cursor: text;
		-webkit-user-select: text;
		user-select: text;
	}

	.build-button {
		display: flex;
		width: 100%;
		align-items: center;
		justify-content: space-between;
		gap: 1rem;
		padding: 0.5rem 0.65rem;
		border: 0;
		border-radius: 0.65rem;
		background: var(--app-surface-raised);
		color: inherit;
		cursor: pointer;
		text-align: left;
	}

	.config-button:hover,
	.build-button:hover,
	.service-log-button:hover {
		background: var(--app-surface-hover);
	}

	.build-copy {
		display: flex;
		flex: 1 1 auto;
		min-width: 0;
		flex-direction: column;
		gap: 0.18rem;
	}

	.build-copy .row-title {
		align-items: center;
	}

	.single-line-title {
		white-space: nowrap;
		overflow: hidden;
	}

	.build-button .row-tail {
		flex: none;
		white-space: nowrap;
	}

	.config-output,
	.build-output {
		border-radius: 0.7rem;
		background: var(--app-bg);
		overflow: auto;
	}

	.build-output {
		max-height: 33vh;
		padding-bottom: 0.75rem;
		overflow-x: hidden;
		overflow-y: auto;
		overflow-anchor: none;
	}

	.service-log-button {
		text-align: left;
	}

	.service-log-button,
	.build-button {
		flex: 1;
		min-width: 0;
	}

	.service-overview-actions {
		display: flex;
		flex: none;
		align-items: center;
		gap: 0.35rem;
	}

	.service-log-output {
		display: flex;
		flex-direction: column;
		max-height: 33vh;
		border-radius: 0.7rem;
		background: var(--app-bg);
		overflow: hidden;
	}

	.service-log-list {
		display: flex;
		min-height: 0;
		flex: 1 1 auto;
		flex-direction: column;
		gap: 0.15rem;
		padding-bottom: 0.75rem;
		overflow-x: hidden;
		overflow-y: auto;
		overflow-anchor: none;
	}

	.service-log-row {
		display: flex;
		align-items: center;
		justify-content: flex-start;
		gap: 1rem;
		border-radius: 0.65rem;
		padding: 0.55rem 0.7rem;
		background: var(--app-surface-raised);
		font-size: 0.78rem;
	}

	.error-log-row {
		background: rgba(141, 61, 61, 0.16);
	}

	.command-log-row {
		background: rgba(29, 155, 240, 0.12);
		color: #d9f0ff;
	}

	.command-status {
		display: inline-grid;
		flex: none;
		width: 1rem;
		height: 1rem;
		place-items: center;
		border-radius: 999px;
		font-size: 0.68rem;
		font-weight: 800;
		line-height: 1;
	}

	.command-status-succeeded {
		background: rgba(78, 198, 112, 0.2);
		color: #77e39a;
	}

	.command-status-failed {
		background: rgba(226, 91, 91, 0.2);
		color: #ff9a96;
	}

	.command-form {
		display: grid;
		flex: none;
		grid-template-columns: minmax(0, 1fr) auto auto;
		gap: 0.45rem;
		padding: 0.55rem;
		background: var(--app-bg);
	}

	.command-form input {
		min-width: 0;
		border: 1px solid var(--app-border);
		border-radius: 0.5rem;
		background: var(--app-control);
		color: var(--app-text);
		padding: 0.46rem 0.58rem;
		font-size: 0.78rem;
		outline: none;
	}

	.command-form input:focus {
		border-color: var(--app-border-strong);
	}

	.command-form button,
	.process-kill-button {
		border: 1px solid var(--app-border);
		border-radius: 0.5rem;
		background: var(--app-control);
		color: var(--app-text-muted);
		padding: 0.42rem 0.56rem;
		font-size: 0.72rem;
		font-weight: 700;
		cursor: pointer;
	}

	.process-kill-button {
		opacity: 0;
		pointer-events: none;
		transform: translateY(-1px);
		transition:
			opacity 120ms ease,
			transform 120ms ease;
	}

	.process-item:hover .process-kill-button,
	.process-item:focus-within .process-kill-button,
	.process-kill-button:focus-visible {
		opacity: 1;
		pointer-events: auto;
		transform: translateY(0);
	}

	.command-form button:disabled {
		cursor: default;
		opacity: 0.5;
	}

	.command-form button:hover:enabled,
	.process-kill-button:hover {
		background: var(--app-control-hover);
		color: var(--app-text);
	}

	.config-output pre {
		margin: 0;
		padding: 0.8rem 0.9rem;
		color: var(--app-text);
		font-size: 0.73rem;
		line-height: 1.45;
		white-space: pre-wrap;
		word-break: break-word;
		font-family: 'SF Mono', 'Monaco', 'Cascadia Code', monospace;
	}

	.project-config-error {
		margin-bottom: 0.65rem;
		padding: 0.65rem 0.8rem;
		border: 1px solid rgba(166, 83, 83, 0.55);
		border-radius: 0.55rem;
		background: rgba(126, 74, 74, 0.14);
		color: #f4d5d5;
		font-size: 0.76rem;
	}

	.project-config-error pre {
		margin: 0.4rem 0 0;
		color: #ffc0bf;
		font-size: 0.72rem;
		line-height: 1.45;
		white-space: pre-wrap;
		word-break: break-word;
		font-family: 'SF Mono', 'Monaco', 'Cascadia Code', monospace;
	}

	.config-output-state {
		display: flex;
		align-items: center;
		gap: 0.45rem;
		padding: 0.8rem 0.9rem;
		color: var(--app-text-muted);
		font-size: 0.76rem;
	}

	.build-list {
		margin-bottom: 0.4rem;
	}

	.build-stream-row {
		justify-content: flex-start;
		padding-inline: 0.7rem;
		font-size: 0.78rem;
	}

	.build-stream-source {
		min-width: 4.5rem;
		color: var(--app-text-subtle);
		font-size: 0.72rem;
		font-weight: 600;
	}

	.row-tail {
		display: flex;
		align-items: center;
		gap: 0.55rem;
		font-size: 0.77rem;
		color: var(--app-text-muted);
	}

	.state-chip {
		border-radius: 999px;
		padding: 0.18rem 0.48rem;
		font-size: 0.68rem;
		font-weight: 700;
		letter-spacing: 0.04em;
		text-transform: uppercase;
		background: rgba(126, 74, 74, 0.22);
		color: #ffc0bf;
	}

	.state-chip-running {
		color: #d4f0da;
		background: rgba(61, 136, 88, 0.18);
	}

	.state-chip-paused {
		color: #d6edfa;
		background: rgba(76, 127, 161, 0.2);
	}

	.state-chip-uncreated {
		color: #c1c7ce;
		background: rgba(102, 107, 114, 0.22);
	}

	.state-chip-created {
		color: #d5dbe2;
		background: rgba(112, 120, 129, 0.22);
	}

	.state-chip-unknown {
		color: #d5dbe2;
		background: rgba(112, 120, 129, 0.22);
	}

	.state-chip-mixed {
		color: #f1ddbb;
		background: rgba(164, 126, 67, 0.18);
	}

	.state-chip-exited {
		color: #ffc0bf;
		background: rgba(126, 74, 74, 0.22);
	}

	.log-row {
		justify-content: flex-start;
		padding-inline: 0.7rem;
		font-size: 0.78rem;
	}

	.log-card .log-list {
		flex: 1 1 auto;
		overflow-x: hidden;
		overflow-y: auto;
	}

	.log-level {
		min-width: 2.7rem;
		border-radius: 999px;
		padding: 0.18rem 0.45rem;
		text-align: center;
		font-size: 0.66rem;
		font-weight: 700;
		text-transform: uppercase;
	}

	.log-ok {
		background: rgba(61, 136, 88, 0.18);
		color: #bef1cd;
	}

	.log-info {
		background: var(--app-control-hover);
		color: var(--app-text-muted);
	}

	.log-warn {
		background: rgba(160, 115, 65, 0.18);
		color: #f0cf9f;
	}

	.log-error {
		background: rgba(141, 61, 61, 0.2);
		color: #ffb6b3;
	}

	.log-time {
		width: 3rem;
		color: var(--app-text-subtle);
		font-variant-numeric: tabular-nums;
	}

	.output-error,
	.output-error .log-message {
		color: #e06c75;
	}

	.build-stream-row .log-message {
		white-space: pre-wrap;
	}

	.log-message {
		min-width: 0;
		overflow-wrap: anywhere;
		color: var(--app-text);
	}

	.process-list {
		display: flex;
		flex-direction: column;
		gap: 0.15rem;
	}

	.process-group {
		display: flex;
		flex-direction: column;
		gap: 0.45rem;
		border-radius: 0.75rem;
		padding: 0.7rem;
		background: var(--app-surface-raised);
	}

	.process-heading {
		display: flex;
		width: 100%;
		align-items: center;
		justify-content: space-between;
		gap: 0.75rem;
		border-radius: 0.55rem;
		padding: 0;
		text-align: left;
	}

	.process-heading:hover {
		color: var(--app-text);
	}

	.process-replica {
		border-radius: 999px;
		padding: 0.18rem 0.48rem;
		background: var(--app-control-hover);
		color: var(--app-text-muted);
		font-size: 0.7rem;
		font-weight: 700;
	}

	.process-table {
		display: flex;
		flex-direction: column;
		gap: 0.18rem;
		overflow: auto;
	}

	.process-cards {
		display: flex;
		flex-direction: column;
		gap: 0.5rem;
	}

	.process-item {
		display: flex;
		flex-direction: column;
		gap: 0.5rem;
		border-radius: 0.55rem;
		background: var(--app-bg);
		padding: 0.6rem;
	}

	.process-meta {
		display: grid;
		grid-template-columns: repeat(auto-fit, minmax(4.5rem, max-content));
		gap: 0.45rem;
	}

	.process-meta-item {
		display: flex;
		flex-direction: column;
		gap: 0.12rem;
		min-width: 0;
	}

	.process-meta-label {
		font-size: 0.66rem;
		font-weight: 700;
		letter-spacing: 0.05em;
		text-transform: uppercase;
		color: var(--app-text-subtle);
	}

	.process-meta-item strong,
	.command-name {
		font-size: 0.8rem;
		font-weight: 600;
		color: var(--app-text);
	}

	.command-card {
		display: grid;
		grid-template-columns: minmax(0, 1fr) auto;
		align-items: start;
		column-gap: 0.8rem;
		row-gap: 0.35rem;
	}

	.process-actions {
		display: inline-flex;
		align-items: center;
		justify-content: flex-end;
		gap: 0.35rem;
		min-width: 0;
	}

	.command-path {
		font-size: 0.68rem;
		color: var(--app-text-subtle);
		font-family: 'SF Mono', 'Monaco', 'Cascadia Code', monospace;
		justify-self: end;
		max-width: 20rem;
		white-space: nowrap;
		overflow: hidden;
		text-overflow: ellipsis;
		text-align: right;
	}

	.danger-kill {
		color: #ffb6b3;
		border-color: rgba(141, 61, 61, 0.36);
	}

	.command-line {
		display: flex;
		flex-wrap: wrap;
		align-items: baseline;
		gap: 0.45rem;
		min-width: 0;
	}

	.command-inline-args {
		font-size: 0.74rem;
		color: var(--app-text-muted);
		font-family: 'SF Mono', 'Monaco', 'Cascadia Code', monospace;
		word-break: break-word;
	}

	.empty-state {
		min-height: 9rem;
	}

	@media (max-width: 700px) {
		.mobile-shell-link { display: block; margin: 0 0.75rem 0.5rem; }
		.workspace.main-view-open .panel {
			display: flex;
			position: absolute;
			inset: 0;
			z-index: 10;
			background: var(--app-bg);
			animation: open-main-view 100ms cubic-bezier(0.16, 1, 0.3, 1);
		}
		.workspace.main-view-open .sidebar { visibility: hidden; }
		.mobile-monitor { display: flex; }
		.desktop-refresh { display: none; }
		.main-back-button { display: inline-flex; flex: none; }
		.panel-header { flex-wrap: wrap; gap: 0.5rem; }
		.panel-heading { flex: 1; flex-direction: row; align-items: center; min-width: 0; gap: 0.5rem; }
		.panel-heading h2 { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
		.panel-project-actions { order: 2; flex-basis: 100%; }
		.content-grid { grid-template-columns: minmax(0, 1fr); }
		.card { min-width: 0; }
		.service-log-header { flex-wrap: wrap; padding: 0 0.55rem 0.55rem; }
		.service-log-button { flex-basis: 100%; }
		.service-overview-actions { margin-left: auto; }
		.panel {
			display: none;
		}

		.workspace {
			grid-template-columns: 1fr;
		}

		.sidebar {
			min-height: 0;
			border-right: 0;
		}

		.sidebar-resizer {
			display: none;
		}
	}

	@keyframes open-main-view {
		from { transform: translateX(12px); }
		to { transform: translateX(0); }
	}

	@media (prefers-reduced-motion: reduce) {
		.workspace.main-view-open .panel { animation: none; }
	}

	@media (max-width: 640px) {
		.sidebar-controls {
			grid-template-columns: auto minmax(0, 1fr) auto;
			gap: 0.42rem;
		}

		.sort-menu select {
			min-width: 0;
			width: 5.9rem;
		}
	}
</style>
