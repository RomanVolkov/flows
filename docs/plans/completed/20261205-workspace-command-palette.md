# Workspace command palette

## Overview

Press ⌘K in the workspace to open New session or Settings, find a ready workflow by name, or choose **Find a harness…**. That command opens a second search for live harness nodes. Choosing a harness selects it, centers it in the visible canvas at the current zoom, and immediately opens its terminal. Closing the terminal leaves the user at that node.

## Context and approach

Use the Svelte frontend and existing desktop bridge. App.svelte owns workspace shortcuts, selection, and dialogs. NewSession.svelte already fetches workflows and handles preparation, input defaults, validation, and digest checks. Canvas.svelte owns the shifted node layout, pan, zoom, auto-fit, and measured viewport. The workspace snapshot contains host summaries plus attempts. Its graph also synthesizes sessions from attempt history, so graph membership alone cannot establish that a terminal is live.

Use the existing Vitest and WebKit Playwright suites. Run the relevant checks after each task and mark items complete as they pass. Paths below are relative to desktop/app/frontend. Keep existing ⌘N, ⌘., canvas navigation, and terminal key handling intact.

## Implementation steps

### Task 1: Build searchable results

**Files:** Create src/lib/palette.ts and src/lib/palette.test.ts. Reuse the types in src/lib/workspace.ts and src/lib/graph.ts.

- [x] Represent actions, workflows, and harnesses with stable IDs. Main results consist of New session, Settings, Find a harness…, and available workflows. Only the nested search lists harnesses.
- [x] Implement case-insensitive fuzzy matching that accepts ordered letters and partial words. Prefer exact names, word prefixes, and contiguous matches. Use deterministic ties. With an empty query show actions first, then workflows by name; list live harnesses by title.
- [x] Build at most one row per harness node from the latest workspace data. Join the live host and matching active attempt to the node, including workflow-owned harnesses. Exclude exited hosts, historical attempts, non-harness nodes, and active-looking attempts without a host. Show title, agent, status and enclosing workflow name when available.
- [x] Test ranking, empty queries, disambiguation of duplicate titles, resumed attempts, and host/attempt status disagreement. Run the focused Vitest file.

### Task 2: Open the workflow run form with a selected workflow

**Files:** Modify src/lib/NewSession.svelte and tests/ui/workspace.pw.ts. Integrate the entry point in Task 3.

- [x] Accept an optional initial workflow ID and the digest displayed by the palette. Compare both against the first ready response. Start in the workflow scenario for this entry point. Apply selectWorkflow once the requested ID is ready so form defaults are populated.
- [x] Preserve the user's edits across same-digest refreshes. If the workflow disappears or its definition changes, require explicit reselection and use the existing validation/digest submission path. If the digest already differs on the first fetch, leave the selection empty and explain that the workflow changed. Opening the form must never submit a run.
- [x] Extract the initial workflow selection decision as a small pure function beside the workflow form helpers in src/lib/workflow.ts. Test matching, preparing, missing and replaced definitions in src/lib/workflow.test.ts. Run those unit tests and the existing workflow dialog tests before continuing.

### Task 3: Wire the two-level keyboard dialog

**Files:** Create src/lib/CommandPalette.svelte. Modify src/App.svelte, src/lib/Shortcuts.svelte and tests/ui/workspace.pw.ts.

- [x] Open a native modal dialog from the workspace shortcut handler. Guard editing fields, other dialogs, active terminals, and repeated keydown. Document ⌘K in keyboard help. Focus the search field on open and restore workspace focus on dismissal.
- [x] Support typing, arrow navigation, Enter, and click with the same activation behavior. Give the input an accessible label and expose the highlighted result to assistive technology. Keep the active result visible and valid as results change.
- [x] Load ready workflows on open using the existing workflows request. Keep actions available while loading or on failure. Refresh during preparation and ignore stale responses after closing. Route results to the existing dialogs.
- [x] Enter Find a harness… with a blank query. Handle the native dialog cancel event and prevent its default close at the nested level. Esc there restores the main query and active command; Esc at the main level closes. Distinguish zero live harnesses (offer New session) from zero matches (allow query editing).
- [x] Cover both levels, focus, keyboard and pointer activation, workflow preselection, removal and digest replacement between palette and form, empty states, and no palette activation in other dialogs or terminal mode. Run the focused WebKit tests against a freshly built frontend.

### Task 4: Center and attach to the chosen live harness

**Files:** Modify src/App.svelte, src/lib/canvas/Canvas.svelte, src/lib/canvas/view.ts, src/lib/canvas/view.test.ts and tests/ui/workspace.pw.ts. Extend tests/ui/desktop.ts fixtures if needed.

- [x] Revalidate the chosen node and exact attempt against the latest snapshot on activation. If it ended, keep the palette usable and update the results. Pass the validated attempt to the existing terminal UI.
- [x] Replace the selection with the chosen node and perform a one-shot center after the inspector layout settles. Measure the actual canvas area, use the shifted node box (including drag offsets), and preserve scale. Mark the view as user-positioned so auto-fit cannot undo the pan.
- [x] Trigger centering even for an already-selected node. Keep ordinary selection and arrow-key reveal behavior unchanged. Close the palette and open the terminal in the same interaction; dismissing the terminal returns focus to the canvas.
- [x] Unit-test center coordinates at different zooms and viewport sizes. In WebKit, pick an offscreen live harness, verify the attached attempt, close its terminal, and verify selection and the node's position at the center of the resized canvas. Exercise an attempt that exits while search is open.
- [x] From desktop/app/frontend run npm run check, npm test, npm run build, and npm run test:ui. When all acceptance checks pass, move this plan to docs/plans/completed/.
