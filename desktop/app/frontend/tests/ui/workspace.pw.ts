import { expect } from '@playwright/test'
import { empty, running, test } from './desktop'

test('boots with an empty workspace and recovers from a lost connection', async ({ page, launch }) => {
  await launch()
  await expect(page.locator('footer')).toContainText('0 nodes')
  await expect(page.locator('.canvas canvas')).toBeVisible()
  await page.evaluate(() => window.mockDesktop.emit('flows:connection', { ok: false, error: 'offline' }))
  await expect(page.getByText(/offline/)).toBeVisible()
  await page.evaluate(() => window.mockDesktop.emit('flows:connection', { ok: true }))
  await expect(page.getByText(/offline/)).toHaveCount(0)
})

test('shows concise tool output in the selected node inspector', async ({ page, launch }) => {
  const toolSnapshot = structuredClone(running)
  toolSnapshot.workspace.nodes![0].kind = 'tool'
  toolSnapshot.workspace.nodes![0].status = 'succeeded'
  toolSnapshot.workspace.nodes![0].outputs = { summary: 'Fetched PROJ-42: https://tracker.example/PROJ-42', raw_log: 'verbose output omitted' }
  toolSnapshot.workspace.attempts = []
  toolSnapshot.sessions = []
  await launch(toolSnapshot)
  await page.keyboard.press('ArrowRight')
  const output = page.getByRole('region', { name: 'Node output' })
  await expect(output).toContainText('Fetched PROJ-42: https://tracker.example/PROJ-42')
  await expect(output).not.toContainText('verbose output omitted')
})

test('removes only fully succeeded or skipped graphs with Cmd+X', async ({ page, launch }) => {
  const snapshot = structuredClone(running)
  snapshot.workspace.nodes = [
    { id: 'finished-root', name: 'Finished workflow', kind: 'workflow', status: 'succeeded', run_id: 'finished-run' },
    { id: 'finished-step', name: 'Fetch ticket', kind: 'tool', status: 'succeeded', run_id: 'finished-run', parent_id: 'finished-root' },
    { id: 'skipped-step', name: 'Notify', kind: 'tool', status: 'skipped', run_id: 'finished-run', parent_id: 'finished-root' },
    { id: 'active-root', name: 'Still running', kind: 'workflow', status: 'running', run_id: 'active-run' },
  ]
  snapshot.workspace.attempts = []
  snapshot.sessions = []
  await launch(snapshot)
  await page.keyboard.press('Meta+x')
  const dialog = page.getByRole('dialog', { name: 'Remove' })
  await expect(dialog).toContainText('1 finished graph and 2 descendants')
  await dialog.getByRole('button', { name: 'Remove' }).click()
  await expect.poll(() => page.evaluate(() => window.mockDesktop.calls.filter(c => c.action === 'removeNode'))).toEqual([
    { action: 'removeNode', args: ['finished-root'] },
  ])
})

test('opens keyboard shortcut help from the toolbar and keyboard', async ({ page, launch }) => {
  await launch()
  await page.getByRole('button', { name: 'Keyboard shortcuts' }).click()
  const help = page.getByRole('dialog', { name: 'Keyboard shortcuts' })
  await expect(help.getByRole('heading', { name: 'Workspace' })).toBeVisible()
  await expect(help.getByText('Fit view')).toBeVisible()
  await expect(help.getByText('Close terminal')).toBeVisible()
  await page.keyboard.press('Meta+w')
  await expect(help).toHaveCount(0)

  await page.keyboard.press('Shift+/')
  await expect(help).toBeVisible()
  await page.keyboard.press('Shift+/')
  await expect(help).toHaveCount(0)
})

test('closes the New session modal with Cmd+W', async ({ page, launch }) => {
  await launch()
  await page.keyboard.press('Meta+n')
  const dialog = page.getByRole('dialog', { name: 'New session' })
  await expect(dialog).toBeVisible()
  await page.keyboard.press('Meta+w')
  await expect(dialog).toHaveCount(0)
})

test('creates a session with the selected harness, folder and prompt', async ({ page, launch }) => {
  await launch()
  await page.keyboard.press('Meta+n')
  const dialog = page.getByRole('dialog', { name: 'New session' })
  await expect(dialog.getByLabel('Agent')).toHaveValue('codex')
  await expect(dialog.getByLabel('Scenario')).toBeFocused()
  await dialog.getByLabel('Repo', { exact: true }).fill('/work/example')
  await dialog.getByLabel('First message').fill('Review the diff')
  await dialog.getByRole('button', { name: 'Create', exact: true }).click()
  await expect(dialog).toHaveCount(0)
  const payload = await page.evaluate(() => window.mockDesktop.calls.find(c => c.action === 'newSession')?.args[0])
  expect(JSON.parse(String(payload))).toMatchObject({
    harness: 'codex', work_dir: '/work/example', prompt: 'Review the diff', request_id: expect.any(String),
  })
  await page.evaluate(data => window.mockDesktop.emit('flows:snapshot', data), running)
  await expect(page.getByRole('heading', { name: 'Review changes' })).toBeVisible()
})

test('accepts a Git URL as the session repository', async ({ page, launch }) => {
  await launch()
  await page.keyboard.press('Meta+n')
  const dialog = page.getByRole('dialog', { name: 'New session' })
  await dialog.getByLabel('Repo', { exact: true }).fill('git@github.com:example/project.git')
  await dialog.getByRole('button', { name: 'Create', exact: true }).click()
  const payload = await page.evaluate(() => window.mockDesktop.calls.find(c => c.action === 'newSession')?.args[0])
  expect(JSON.parse(String(payload))).toMatchObject({ work_dir: 'git@github.com:example/project.git' })
})

test('selects a canvas node, opens its terminal, sends input and detaches', async ({ page, launch }) => {
  await launch(running)
  await expect(page.locator('footer')).toContainText('1 nodes')
  await page.keyboard.press('ArrowRight')
  await expect(page.getByRole('heading', { name: 'Review changes' })).toBeVisible()
  await page.keyboard.press('Meta+Enter')
  const terminal = page.getByRole('dialog', { name: 'Review changes' })
  await expect(terminal.getByText('Mock shell')).toBeVisible()
  await expect(terminal.locator('canvas')).toBeVisible()
  await page.evaluate(() => {
    window.mockDesktop.emit('flows:terminal:terminal:attempt-1', {
      kind: 7,
      data: JSON.stringify({
        title: 'Updated shell', cols: 20, rows: 4, fg: 0xffffff, bg: 0x101019,
        cursor: { x: 1, y: 0, visible: true, style: 'block' },
        lines: [{ y: 0, cells: [{ t: 'x' }] }],
      }),
    })
  })
  await expect(terminal.getByText('Updated shell')).toBeVisible()
  await terminal.getByLabel('terminal input').press('x')
  await expect.poll(() => page.evaluate(() => window.mockDesktop.calls)).toContainEqual({
    action: 'input', args: ['terminal:attempt-1', 'x'],
  })
  await page.keyboard.press('Meta+w')
  await expect(terminal).toHaveCount(0)
  await expect(page.locator('.canvas canvas')).toBeFocused()
  await page.keyboard.press('ArrowRight')
  await expect(page.getByRole('heading', { name: 'Review changes' })).toBeVisible()
  await expect.poll(() => page.evaluate(() => window.mockDesktop.calls)).toContainEqual({
    action: 'detach', args: ['terminal:attempt-1'],
  })
  await page.evaluate(data => window.mockDesktop.emit('flows:snapshot', data), empty)
  await expect(page.getByRole('heading', { name: 'Review changes' })).toHaveCount(0)
  await expect(page.locator('footer')).toContainText('0 nodes')
})

test('requests a harness generated node title from the inspector', async ({ page, launch }) => {
  await launch(running)
  await page.keyboard.press('ArrowRight')
  await expect(page.getByRole('heading', { name: 'Review changes' })).toBeVisible()
  await page.getByRole('button', { name: 'Auto rename with harness' }).click()
  await expect.poll(() => page.evaluate(() => window.mockDesktop.calls)).toContainEqual({
    action: 'autoRenameNode', args: ['node-1'],
  })
})

test('keeps auto rename errors attached to their node', async ({ page, launch }) => {
  const graph = structuredClone(running)
  graph.workspace.nodes!.push({ id: 'node-2', name: 'Follow up', kind: 'group', status: 'succeeded', run_id: 'run-1' })
  await launch(graph)
  await page.evaluate(() => {
    const app = window.go.main.App
    const request = app.Request
    app.Request = async (action, payload) => {
      if (action === 'autoRenameNode') throw new Error('Codex failed')
      return request(action, payload)
    }
  })
  await page.keyboard.press('ArrowRight')
  await page.keyboard.press('ArrowUp')
  await page.getByRole('button', { name: 'Auto rename with harness' }).click()
  await expect(page.getByText('Error: Codex failed')).toBeVisible()
  await page.keyboard.press('ArrowDown')
  await expect(page.getByRole('heading', { name: 'Follow up' })).toBeVisible()
  await expect(page.getByText('Error: Codex failed')).toHaveCount(0)
})

test('auto renames every harness in a multi-node selection', async ({ page, launch }) => {
  const graph = structuredClone(running)
  graph.workspace.nodes!.push({ id: 'node-2', name: 'Another session', kind: 'session', status: 'succeeded', run_id: 'run-1' })
  graph.workspace.attempts!.push({ id: 'attempt-2', node_id: 'node-2', number: 1, status: 'succeeded', started_at: 2_000_000 })
  await launch(graph)
  await page.locator('.canvas canvas').focus()
  await page.keyboard.press('Meta+a')
  const selection = page.getByRole('complementary')
  await expect(selection.getByRole('heading', { name: '2 nodes' })).toBeVisible()
  const rename = selection.getByRole('button', { name: 'Auto rename 2' })
  await expect(rename).toBeEnabled()
  await page.keyboard.press('Shift+R')
  await expect.poll(() => page.evaluate(() => window.mockDesktop.calls.filter(c => c.action === 'autoRenameNode'))).toEqual([
    { action: 'autoRenameNode', args: ['node-1'] },
    { action: 'autoRenameNode', args: ['node-2'] },
  ])
})

test('opens saved output for a failed harness attempt without attaching it', async ({ page, launch }) => {
  const failed = structuredClone(running)
  failed.workspace.nodes![0].status = 'failed'
  failed.workspace.attempts![0].status = 'failed'
  failed.sessions = []
  await launch(failed)
  await page.keyboard.press('ArrowRight')
  await page.getByRole('button', { name: 'Open saved output' }).click()
  const terminal = page.getByRole('dialog', { name: 'Review changes' })
  await expect(terminal.getByText('Saved output · read only')).toBeVisible()
  await expect.poll(() => page.evaluate(() => window.mockDesktop.calls.some(c => c.action === 'attachScreen'))).toBe(false)
  await expect.poll(() => page.evaluate(() => window.mockDesktop.calls.some(c => c.action === 'preview'))).toBe(true)
})

test('uses the native terminal bridge without opening a duplicate canvas attach', async ({ page, launch }) => {
  await launch(running, { native: true })
  await page.keyboard.press('ArrowRight')
  await page.keyboard.press('Meta+Enter')
  const terminal = page.getByRole('dialog', { name: 'Review changes' })
  await expect(terminal).toHaveAttribute('data-renderer', 'native')
  await expect.poll(() => page.evaluate(() => window.mockDesktop.calls.some(c => c.action === 'openNative'))).toBe(true)
  expect(await page.evaluate(() => window.mockDesktop.calls.some(c => c.action === 'attachScreen'))).toBe(false)

  await page.evaluate(() => {
    window.mockDesktop.emit('flows:terminal-native:native:attempt-1', { type: 'title', title: 'Native Ghostty' })
    window.mockDesktop.emit('flows:terminal-native:native:attempt-1', { type: 'scrollbar', scrolled: 12 })
    window.mockDesktop.emit('flows:terminal-native:native:attempt-1', { type: 'input_owner', owner_id: 'other', is_owner: false })
  })
  await expect(terminal.getByText('Native Ghostty')).toBeVisible()
  await expect.poll(() => page.evaluate(() => window.mockDesktop.calls.some(
    c => c.action === 'layoutNativeScrollLabel' && c.args[0] === 'native:attempt-1',
  ))).toBe(true)
  await expect(terminal.getByText(/↑ 12 lines back/)).toHaveCount(0)
  await expect(terminal.getByText(/Viewing · input owned by another terminal/)).toBeVisible()

  await terminal.getByRole('button', { name: 'Claim input' }).click()
  await expect.poll(() => page.evaluate(() => window.mockDesktop.calls)).toContainEqual({
    action: 'claimNativeInput', args: ['native:attempt-1'],
  })
  await expect(terminal.getByText(/Viewing · input owned by another terminal/)).toHaveCount(0)

  await page.evaluate(() => {
    window.mockDesktop.emit('flows:terminal-native:native:attempt-1', { type: 'close_requested' })
  })
  await expect(terminal).toHaveCount(0)
  await expect.poll(() => page.evaluate(() => window.mockDesktop.calls)).toContainEqual({
    action: 'detach', args: ['native:attempt-1'],
  })
})

test('falls back cleanly to canvas when native attach fails without duplicating ownership', async ({ page, launch }) => {
  await launch(running, { native: true })
  await page.evaluate(() => {
    window.go.main.App.OpenNativeTerminal = async () => {
      throw new Error('native terminal unavailable')
    }
  })
  await page.keyboard.press('ArrowRight')
  await page.keyboard.press('Meta+Enter')
  const terminal = page.getByRole('dialog', { name: 'Review changes' })
  await expect(terminal).toHaveAttribute('data-renderer', 'canvas')
  await expect(terminal.getByText('Mock shell')).toBeVisible()
  expect(await page.evaluate(() => window.mockDesktop.calls.filter(c => c.action === 'attachScreen').length)).toBe(1)
})

for (const kind of ['Workflow', 'Tool']) {
  test(`starts the authoring interview for the selected ${kind.toLowerCase()}`, async ({ page, launch }) => {
    await launch()
    await page.getByRole('button', { name: /New session/ }).click()
    const dialog = page.getByRole('dialog', { name: 'New session' })
    await dialog.getByLabel('Scenario').selectOption('authoring')
    await dialog.getByRole('button', { name: new RegExp('^' + kind + '$', 'i') }).click()
    const start = dialog.getByRole('button', { name: 'Create', exact: true })
    await expect(start).toBeDisabled()
    await dialog.getByLabel('What’s the main idea?').fill('Review open merge requests')
    await start.click()
    await expect(dialog).toHaveCount(0)
    const body = await page.evaluate(() => window.mockDesktop.calls.find(c => c.action === 'newSession')?.args[0])
    const { prompt } = JSON.parse(String(body))
    expect(prompt).toContain('one decision per turn')
    expect(prompt).toContain('core.harness')
    expect(prompt).toContain('flows validate "<package-directory>" --json --check-dependencies')
    expect(prompt).toContain('Existing tools to reuse')
    expect(prompt).toContain('Actions and shared tools to implement')
    expect(prompt).toContain('Harness steps')
    expect(prompt).toContain('Wait for explicit approval before writing implementation files')
    expect(prompt).toContain('The user selected: ' + kind.toLowerCase())
    expect(prompt).toContain('Their main idea: Review open merge requests')
  })
}

for (const kind of ['workflow', 'tool']) {
  test(`starts an improvement interview for an existing ${kind}`, async ({ page, launch }) => {
    await launch()
    const base = { kind, id: 'review', version: '2.1.0', path: '/library/review' }
    await page.evaluate(entry => {
      const app = window.go.main.App
      const request = app.Request
      app.Request = (action, payload) => action === 'library'
        ? Promise.resolve(JSON.stringify({ entries: [entry] }))
        : request(action, payload)
    }, base)
    await page.getByRole('button', { name: /New session/ }).click()
    const dialog = page.getByRole('dialog', { name: 'New session' })
    await dialog.getByLabel('Scenario').selectOption('authoring')
    await dialog.getByRole('button', { name: new RegExp('^' + kind + '$', 'i') }).click()
    await dialog.getByLabel(`Existing ${kind} to improve`, { exact: false }).selectOption(base.path)
    await dialog.getByLabel('What would you like to improve?').fill('Include a review summary')
    await dialog.getByRole('button', { name: 'Create', exact: true }).click()
    await expect(dialog).toHaveCount(0)
    const body = await page.evaluate(() => window.mockDesktop.calls.find(c => c.action === 'newSession')?.args[0])
    const { prompt } = JSON.parse(String(body))
    expect(prompt).toContain(JSON.stringify(base))
    expect(prompt).toContain('Include a review summary')
    expect(prompt).toContain('increment the manifest version')
  })
}

test('launches a ready imported workflow with typed inputs', async ({ page, launch }) => {
  await launch(running)
  await page.getByRole('button', { name: /New session/ }).click()
  const dialog = page.getByRole('dialog', { name: 'New session' })
  await dialog.getByLabel('Scenario').selectOption('workflow')
  const workflow = dialog.getByLabel('Workflow', { exact: true })
  await expect(workflow.getByRole('option')).toHaveText(['Select a workflow', 'external-review · 1.0.0'])
  await workflow.selectOption('external-review')
  await dialog.getByLabel('limit').fill('7')
  await dialog.getByRole('group', { name: /drafts/ }).getByRole('button', { name: 'No' }).click()
  await dialog.getByRole('button', { name: 'Create', exact: true }).click()
  await expect(dialog).toHaveCount(0)
  const body = await page.evaluate(() => window.mockDesktop.calls.find(c => c.action === 'runWorkflow')?.args[0])
  expect(JSON.parse(String(body))).toMatchObject({
    workflow_id: 'external-review', expected_digest: 'first-revision', work_dir: '/repo',
    inputs: { limit: 7, drafts: false },
  })
})

test('refreshes the launcher when a selected workflow becomes stale', async ({ page, launch }) => {
  await launch()
  await page.evaluate(() => {
    const app = window.go.main.App
    const request = app.Request
    let stale = false
    app.Request = async (action, payload) => {
      if (action === 'runWorkflow') {
        stale = true
        throw Error('Workflow changed since it was selected')
      }
      if (action === 'workflows' && stale) return JSON.stringify({ workflows: [], preparing: false })
      return request(action, payload)
    }
  })
  await page.getByRole('button', { name: /New session/ }).click()
  const dialog = page.getByRole('dialog', { name: 'New session' })
  await dialog.getByLabel('Scenario').selectOption('workflow')
  const workflow = dialog.getByLabel('Workflow', { exact: true })
  await workflow.selectOption('external-review')
  await dialog.getByLabel('limit').fill('7')
  await dialog.getByRole('group', { name: /drafts/ }).getByRole('button', { name: 'Yes' }).click()
  await dialog.getByRole('button', { name: 'Create', exact: true }).click()
  await expect(dialog.getByRole('alert')).toHaveText(/Workflow changed/)
  await expect(workflow.getByRole('option')).toHaveText(['No ready workflows'])
  await expect(dialog.getByRole('button', { name: 'Create', exact: true })).toBeDisabled()
})

test('exports a workflow and previews its tools before importing the archive', async ({ page, launch }) => {
  await launch()
  await page.evaluate(() => {
    const app = window.go.main.App
    const request = app.Request
    const path = '/shared/review.flows'
    const workflow = { kind: 'workflow', id: 'review', version: '1.0', path: '/workflows/review', status: 'ready' }
    app.Request = async (action, payload) => {
      if (action === 'library') return JSON.stringify({ entries: [workflow] })
      if (action === 'exportArchive' && payload === workflow.id || action === 'chooseArchive') return JSON.stringify(path)
      if (action === 'previewArchive' && payload === path) return JSON.stringify({
        manifest: { entry_id: workflow.id, packages: [workflow, { kind: 'tool', id: 'reviewer', version: '2.0' }] },
        engine_compatible: true, status: 'new',
      })
      if (action === 'importArchive' && payload === path) return JSON.stringify(workflow.id)
      return request(action, payload)
    }
  })
  await page.getByRole('button', { name: 'Settings', exact: true }).click()
  await page.getByLabel('Workflow to export').selectOption('review')
  await page.getByRole('button', { name: 'Export .flows…' }).click()
  await expect(page.getByRole('status')).toContainText('/shared/review.flows')
  await page.getByRole('button', { name: 'Import…', exact: true }).click()
  const dialog = page.getByRole('dialog', { name: 'Import workflow or tool' })
  await dialog.getByRole('button', { name: 'Choose .flows file…' }).click()
  await expect(dialog.getByText('tool · reviewer · 2.0')).toBeVisible()
  await dialog.getByRole('button', { name: 'Import', exact: true }).click()
  await expect(dialog).toHaveCount(0)
})

test('shows invalid packages in Settings and clears resolved diagnostics', async ({ page, launch }) => {
  await launch()
  await page.evaluate(() => {
    const app = window.go.main.App
    const request = app.Request
    let reads = 0
    app.Request = async (action, payload) => {
      if (action !== 'library') return request(action, payload)
      if (++reads > 1) return JSON.stringify({ entries: [] })
      return JSON.stringify({
        entries: [{ id: 'broken-tool', kind: 'tool', status: 'invalid', path: '/tools/broken-tool',
          diagnostics: [{ message: 'Go build failed' }] }],
        malformed: [{ id: 'broken-workflow', kind: 'workflow', status: 'invalid', path: '/workflows/broken-workflow',
          diagnostics: [{ message: 'Malformed workflow YAML' }] }],
      })
    }
  })
  await page.getByRole('button', { name: 'Settings', exact: true }).click()
  const settings = page.getByRole('dialog', { name: 'Settings' })
  await expect(settings.getByText('broken-tool')).toBeVisible()
  await expect(settings.getByText('Go build failed')).toBeVisible()
  await expect(settings.getByText('broken-workflow')).toBeVisible()
  await expect(settings.getByText('Malformed workflow YAML')).toBeVisible()
  await expect(settings.getByRole('list', { name: 'Package preparation' })).toHaveCount(0)
})

test('keeps Settings section labels apart and closes with Cmd+W', async ({ page, launch }) => {
  await launch()
  await page.getByRole('button', { name: 'Settings', exact: true }).click()
  const dialog = page.getByRole('dialog', { name: 'Settings' })
  await expect(dialog.getByText('Version 1.1.7')).toBeVisible()
  const navigation = dialog.getByRole('navigation', { name: 'Settings sections' })
  const scheduled = navigation.getByRole('button', { name: /Scheduled workflows/ })
  const title = scheduled.locator('strong')
  const subtitle = scheduled.locator('small')
  await expect(title).toBeVisible()
  await expect(subtitle).toBeVisible()
  const titleBox = await title.boundingBox()
  const subtitleBox = await subtitle.boundingBox()
  expect(titleBox).not.toBeNull()
  expect(subtitleBox).not.toBeNull()
  expect(titleBox!.y + titleBox!.height).toBeLessThanOrEqual(subtitleBox!.y)

  await page.keyboard.press('Meta+w')
  await expect(dialog).toHaveCount(0)
})

test('configures desktop workflow notifications in Settings', async ({ page, launch }) => {
  await launch()
  await page.getByRole('button', { name: 'Settings', exact: true }).click()
  const settings = page.getByRole('dialog', { name: 'Settings' })
  const desktopAlerts = settings.getByLabel('Desktop alerts')
  await expect(desktopAlerts).toBeChecked()
  await desktopAlerts.uncheck()
  await expect.poll(() => page.evaluate(() => window.mockDesktop.calls)).toContainEqual({
    action: 'saveSettings', args: [expect.stringContaining('"desktop_alerts":false')],
  })
  await expect(settings.getByLabel('Play sound')).toBeDisabled()
})

test('stores and removes global environment variables from Settings', async ({ page, launch }) => {
  await launch()
  await page.evaluate(() => {
    const app = window.go.main.App
    const request = app.Request
    let names: string[] = []
    app.Request = async (action, payload) => {
      if (action === 'environment') return JSON.stringify({ names })
      if (action === 'saveEnvironment') {
        const item = JSON.parse(payload)
        if (!names.includes(item.name)) names.push(item.name)
        return JSON.stringify({ name: item.name })
      }
      if (action === 'deleteEnvironment') {
        names = names.filter(name => name !== payload)
        return JSON.stringify({ deleted: payload })
      }
      return request(action, payload)
    }
  })
  await page.getByRole('button', { name: 'Settings', exact: true }).click()
  const dialog = page.getByRole('dialog', { name: 'Settings' })
  await dialog.getByRole('button', { name: /Environment/ }).click()
  await dialog.getByLabel('Variable name').fill('YOUTRACK_TOKEN')
  await dialog.getByLabel('Value').fill('secret-token')
  await dialog.getByRole('button', { name: 'Save variable' }).click()
  await expect(dialog.getByText('YOUTRACK_TOKEN')).toBeVisible()
  await expect(dialog.getByText('secret-token')).toHaveCount(0)
  await dialog.getByRole('button', { name: 'Remove' }).click()
  await expect(dialog.getByText('YOUTRACK_TOKEN')).toHaveCount(0)
})

test('renders adaptive workflow controls and reports missing required inputs', async ({ page, launch }) => {
  await launch(running)
  await page.evaluate(() => {
    localStorage.setItem('flows.repos', JSON.stringify(['/recent']))
    const app = window.go.main.App
    const request = app.Request
    app.Request = async (action, payload) => action === 'workflows' ? JSON.stringify({ preparing: false, workflows: [{
      id: 'external-review', version: '1.0.0', digest: 'revision', form: { fields: [
        { name: 'directory', type: 'string', required: true, control: 'folder' },
        { name: 'provider', type: 'string', enum: ['github', 'gitlab'], control: 'segmented' },
        { name: 'mode', type: 'string', enum: ['one', 'two'], control: 'select' },
        { name: 'repositories', type: 'array', control: 'repos' },
      ] },
    }] }) : request(action, payload)
  })
  await page.getByRole('button', { name: /New session/ }).click()
  const dialog = page.getByRole('dialog', { name: 'New session' })
  await dialog.getByLabel('Scenario').selectOption('workflow')
  await dialog.getByLabel('Workflow', { exact: true }).selectOption('external-review')
  const create = dialog.getByRole('button', { name: 'Create', exact: true })
  await create.click()
  await expect(dialog.getByRole('alert')).toHaveText('This field is required.')
  const folder = dialog.getByLabel('directory')
  await expect(folder).toHaveAttribute('list', 'workflow-recent-folders')
  await folder.fill('/recent')
  await dialog.getByRole('button', { name: 'gitlab' }).click()
  await dialog.getByLabel('mode').selectOption({ label: 'two' })
  const rows = dialog.getByRole('group', { name: 'repositories' })
  await rows.getByRole('button', { name: 'Add item' }).click()
  await rows.getByLabel('repositories item 1', { exact: true }).fill(' /recent ')
  await rows.getByRole('button', { name: 'Add item' }).click()
  await rows.getByRole('button', { name: 'Remove repositories item 2' }).click()
  await create.click()
  await expect(dialog).toHaveCount(0)
  const body = await page.evaluate(() => window.mockDesktop.calls.find(c => c.action === 'runWorkflow')?.args[0])
  expect(JSON.parse(String(body)).inputs).toEqual({
    directory: '/recent', provider: 'gitlab', mode: 'two', repositories: ['/recent'],
  })
})

test('answers a pending workflow approval from the Canvas inspector', async ({ page, launch }) => {
  const snapshot = {
    workspace: { cursor: 1, nodes: [{ id: 'approval', name: 'Approve the change', kind: 'tool',
      status: 'waiting_for_input', run_id: 'run', wait: { kind: 'human', ref: 'question' } }], edges: [], attempts: [] },
    sessions: [],
  }
  await launch(snapshot)
  await page.evaluate(() => {
    const app = window.go.main.App
    const request = app.Request
    app.Request = async (action, payload) => {
      if (action === 'notifications') return JSON.stringify([{ node_id: 'approval', question: {
        id: 'question', prompt: 'Continue with the requested change?', options: ['approve', 'reject'],
      } }])
      if (action === 'answerQuestion') {
        window.mockDesktop.calls.push({ action, args: [payload] })
        return '{}'
      }
      return request(action, payload)
    }
  })
  await page.keyboard.press('ArrowRight')
  const question = page.getByRole('region', { name: 'Workflow question' })
  await expect(question.getByText('Continue with the requested change?')).toBeVisible()
  await question.getByRole('button', { name: 'Approve', exact: true }).click()
  await expect(question).toHaveCount(0)
  const body = await page.evaluate(() => window.mockDesktop.calls.find(c => c.action === 'answerQuestion')?.args[0])
  expect(JSON.parse(String(body))).toEqual({ id: 'question', answer: 'approve' })
})

test('allows import while a workflow dependency is missing', async ({ page, launch }) => {
  await launch()
  await page.evaluate(() => {
    const app = window.go.main.App
    const request = app.Request
    app.Request = async (action, payload) => {
      if (action === 'choosePackageFolder') return JSON.stringify('/fixtures/workflow')
      if (action === 'validatePackage') return JSON.stringify({ id: 'needs-tool', kind: 'workflow',
        valid: false, importable: true, diagnostics: [{ file: 'workflow.yaml', line: 4, column: 3, message: 'Tool is missing' }] })
      if (action === 'previewPackage') return JSON.stringify({ version: '1.0.0', status: 'new' })
      if (action === 'importPackage') {
        window.mockDesktop.calls.push({ action, args: [payload] })
        return '{}'
      }
      return request(action, payload)
    }
  })
  await page.getByRole('button', { name: 'Settings', exact: true }).click()
  await page.getByRole('button', { name: 'Import…', exact: true }).click()
  const dialog = page.getByRole('dialog', { name: 'Import workflow or tool' })
  await dialog.getByRole('button', { name: 'Choose folder…' }).click()
  await expect(dialog.getByText('Tool is missing')).toBeVisible()
  await dialog.getByRole('button', { name: 'Import', exact: true }).click()
  await expect(dialog).toHaveCount(0)
  const body = await page.evaluate(() => window.mockDesktop.calls.find(c => c.action === 'importPackage')?.args[0])
  expect(JSON.parse(String(body))).toEqual({ directory: '/fixtures/workflow' })
})

test('displays pending required result and interrupted workflow recovery in the inspector', async ({ page, launch }) => {
  const liveShaped = structuredClone(running)
  liveShaped.workspace.nodes = [
    { id: 'wf-root', name: 'classify-pipeline', kind: 'group', status: 'running', run_id: 'wf-run-1' },
    {
      id: 'wf-step', name: 'classify', kind: 'session', status: 'running', run_id: 'wf-run-1', parent_id: 'wf-root',
      attempt_id: 'attempt-1', detail: 'Awaiting required workflow result submission.',
    },
  ]
  liveShaped.workspace.attempts = [{ id: 'attempt-1', node_id: 'wf-step', number: 1, status: 'running', started_at: 1_000_000 }]
  liveShaped.sessions = [{ session_id: 'session-1', attempt_id: 'attempt-1', status: 'running', command: 'codex', work_dir: '/repo', child: { pid: 42 } }]

  await launch(liveShaped)
  // Select the live shaped step (second node in order)
  await page.keyboard.press('ArrowRight')
  await page.keyboard.press('ArrowRight')
  const pending = page.getByRole('region', { name: 'Pending workflow result' })
  await expect(pending).toBeVisible()
  await expect(pending).toContainText('required workflow output')
  await expect(page.getByRole('button', { name: 'Stop', exact: true })).toBeVisible()

  // Transition to interrupted workflow state after daemon restart
  const interrupted = structuredClone(liveShaped)
  interrupted.workspace.nodes![0].status = 'interrupted'
  interrupted.workspace.nodes![0].detail = 'daemon restarted before the workflow finished (affected step: classify)'
  interrupted.workspace.nodes![1].status = 'interrupted'
  interrupted.workspace.nodes![1].detail = 'daemon restarted; workflow step has no active result receiver'
  interrupted.workspace.attempts![0].status = 'interrupted'
  interrupted.sessions = []
  await page.evaluate(data => window.mockDesktop.emit('flows:snapshot', data), interrupted)

  const recovery = page.getByRole('region', { name: 'Workflow recovery' })
  await expect(recovery).toBeVisible()
  await expect(recovery).toContainText('Affected step: classify')
  await expect(recovery).toContainText('repeats the whole run, including successful steps with side effects')

  await recovery.getByRole('button', { name: 'Retry whole workflow', exact: true }).click()
  const retryCall = await page.evaluate(() => window.mockDesktop.calls.find(c => c.action === 'retryWorkflow')?.args[0])
  expect(JSON.parse(String(retryCall))).toMatchObject({ prior_run_id: 'wf-run-1', request_id: expect.any(String) })
})

test('requires explicit version selection in the inspector when a pinned retry artifact is missing', async ({ page, launch }) => {
  const interrupted = structuredClone(running)
  interrupted.workspace.nodes = [
    {
      id: 'wf-root', name: 'pinned-pipeline', kind: 'group', status: 'interrupted', run_id: 'wf-run-missing',
      detail: 'daemon restarted before the workflow finished (affected step: classify)',
    },
    {
      id: 'wf-step', name: 'classify', kind: 'session', status: 'interrupted', run_id: 'wf-run-missing', parent_id: 'wf-root',
      detail: 'daemon restarted; workflow step has no active result receiver',
    },
  ]
  interrupted.workspace.attempts = []
  interrupted.sessions = []

  await launch(interrupted)
  await page.evaluate(() => {
    const app = window.go.main.App
    const orig = app.Request
    app.Request = async (action, payload) => {
      if (action === 'retryWorkflow') {
        window.mockDesktop.calls.push({ action, args: [payload] })
        throw new Error('pinned_artifacts_unavailable: Cannot retry pinned workflow pinned-pipeline because required artifacts are unavailable (pinned tool build my-tool (cache-1)). Select another workflow version to launch a new run.')
      }
      return orig(action, payload)
    }
  })

  await page.keyboard.press('ArrowRight')
  const recovery = page.getByRole('region', { name: 'Workflow recovery' })
  await expect(recovery).toBeVisible()
  await recovery.getByRole('button', { name: 'Retry whole workflow', exact: true }).click()

  await expect(recovery.getByRole('alert')).toContainText('pinned tool build my-tool (cache-1)')
  const selectVersionBtn = recovery.getByRole('button', { name: 'Select another workflow version', exact: true })
  await expect(selectVersionBtn).toBeVisible()

  // Verify nothing was launched automatically via runWorkflow
  const autoRuns = await page.evaluate(() => window.mockDesktop.calls.filter(c => c.action === 'runWorkflow'))
  expect(autoRuns).toEqual([])

  // Clicking explicit version selection opens the New session / workflow picker dialog
  await selectVersionBtn.click()
  await expect(page.getByRole('dialog', { name: 'New session' })).toBeVisible()
})

test('shows why a selected package cannot be imported', async ({ page, launch }) => {
  await launch()
  await page.evaluate(() => {
    const app = window.go.main.App
    const request = app.Request
    app.Request = async (action, payload) => {
      if (action === 'choosePackageFolder') return JSON.stringify('/fixtures/broken')
      if (action === 'validatePackage') return JSON.stringify({valid:false, importable:false,
        diagnostics:[{file:'workflow.yaml',line:4,column:2,message:'Invalid node identifier'}]})
      return request(action, payload)
    }
  })
  await page.getByRole('button', {name:'Settings',exact:true}).click()
  await page.getByRole('button', {name:'Import…',exact:true}).click()
  const dialog = page.getByRole('dialog', {name:'Import workflow or tool'})
  await dialog.getByRole('button', {name:'Choose folder…'}).click()
  await expect(dialog.getByRole('alert')).toContainText('Package validation failed')
  await expect(dialog.getByText('workflow.yaml:4:2 Invalid node identifier')).toBeVisible()
  await expect(dialog.getByRole('button',{name:'Import',exact:true})).toHaveCount(0)
  await page.keyboard.press('Escape')
  await expect(page.getByRole('dialog',{name:'Settings'})).toBeVisible()
})

test('shows the welcome guide once and reopens it from Settings', async ({ page, launch }) => {
  await launch(running, { firstLaunch: true })
  const guide = page.getByRole('dialog', { name: 'Welcome to Flows' })
  await guide.getByRole('button', { name: 'Next slide' }).click()
  await expect(guide.getByRole('heading', { name: 'Make your own workflow' })).toBeVisible()
  await page.keyboard.press('ArrowRight')
  await expect(guide.getByRole('heading', { name: 'Schedule recurring work' })).toBeVisible()
  await page.keyboard.press('ArrowRight')
  await expect(guide.getByRole('heading', { name: 'Jump anywhere with ⌘K' })).toBeVisible()
  const image = guide.getByRole('img')
  await image.evaluate(el => (el as HTMLImageElement).decode())
  for (const height of [720, 440]) {
    await page.setViewportSize({ width: 900, height })
    const preview = await image.boundingBox()
    const heading = await guide.getByRole('heading').boundingBox()
    expect(preview!.y + preview!.height).toBeLessThan(heading!.y)
  }
  await expect(guide.getByRole('button', { name: 'Next slide' })).toBeDisabled()
  await page.keyboard.press('Meta+w')
  await expect(guide).toHaveCount(0)
  await page.reload()
  await page.getByRole('button', { name: 'Settings', exact: true }).click()
  await page.getByRole('button', { name: 'Show welcome guide again' }).click()
  await expect(guide.getByRole('heading', { name: 'Start a session' })).toBeVisible()
  await guide.getByRole('button', { name: 'Start a session' }).click()
  await expect(page.getByRole('dialog', { name: 'New session' })).toBeVisible()
})

test('command palette navigates two levels and restores workspace focus', async ({page,launch}) => {
  await launch()
  const trigger = page.getByRole('button',{name:'Settings',exact:true})
  await trigger.focus()
  await page.keyboard.press('Meta+k')
  const palette = page.getByRole('dialog',{name:'Command palette'})
  const input = palette.getByRole('combobox')
  await expect(input).toBeFocused()
  await input.fill('fnd')
  await input.press('Enter')
  await expect(input).toHaveValue('')
  await expect(palette.getByText('No agents running.')).toBeVisible()
  await expect(palette.getByRole('option',{name:/New session/})).toBeVisible()
  await page.keyboard.press('Escape')
  await expect(input).toHaveValue('fnd')
  await page.keyboard.press('Escape')
  await expect(trigger).toBeFocused()
  await page.keyboard.press('Meta+k')
  await input.press('ArrowDown')
  await input.press('Enter')
  await expect(page.getByRole('dialog',{name:'Settings'})).toBeVisible()
  await page.keyboard.press('Meta+k')
  await expect(palette).toHaveCount(0)
})

for (const state of ['available','changed','removed']) {
  test('command palette opens the workflow form when the choice is '+state, async ({page,launch}) => {
    await launch()
    await page.keyboard.press('Meta+k')
    await page.getByRole('combobox').fill('ext rev')
    const row=page.getByRole('option',{name:/external-review/})
    await expect(row).toBeVisible()
    await page.evaluate(state=>{
      const app=window.go.main.App, original=app.Request
      app.Request=async(action,payload)=>{
        const value=await original(action,payload)
        if(action!=='workflows'||state==='available')return value
        const result=JSON.parse(value)
        if(state==='changed')result.workflows[0].digest='new'
        else result.workflows=[]
        return JSON.stringify(result)
      }
    },state)
    await row.click()
    const form=page.getByRole('dialog',{name:'New session'})
    await expect(form.getByLabel('Scenario')).toHaveValue('workflow')
    await expect(form.getByLabel('Workflow',{exact:true})).toHaveValue(state==='available'?'external-review':'')
    if(state!=='available')await expect(form.getByRole('alert')).toBeVisible()
    expect(await page.evaluate(()=>window.mockDesktop.calls.some(c=>c.action==='runWorkflow'))).toBe(false)
  })
}

test('command palette centers the picked live harness and opens its terminal', async ({page,launch}) => {
  await launch(running,{native:true})
  const canvas=page.locator('.canvas canvas')
  await canvas.dispatchEvent('wheel',{deltaX:2400,deltaY:1800,deltaMode:0})
  await page.keyboard.press('Meta+k')
  await page.getByRole('option',{name:/Find an agent/}).click()
  const input=page.getByRole('combobox',{name:'Find an agent'})
  await input.fill('nomatch')
  await expect(page.getByText('No matches.')).toBeVisible()
  await input.fill('rv ch')
  await input.press('Enter')
  const terminal=page.getByRole('dialog',{name:'Review changes'})
  await expect(terminal).toHaveAttribute('data-renderer','native')
  await page.keyboard.press('Meta+k')
  await expect(page.getByRole('dialog',{name:'Command palette'})).toHaveCount(0)
  await terminal.getByTitle(/Close/).click()
  await expect(canvas).toBeFocused()
  await expect(page.getByRole('heading',{name:'Review changes'})).toBeVisible()
  // Double-click the center after the inspector has taken its share of the canvas.
  await canvas.dblclick()
  await expect(terminal).toBeVisible()
  expect(await page.evaluate(()=>window.mockDesktop.calls.filter(c=>c.action==='openNative').map(c=>c.args[0]))).toEqual(['attempt-1','attempt-1'])
})

test('command palette removes a harness when its host exits during search', async ({page,launch}) => {
  await launch(running)
  await page.keyboard.press('Meta+k')
  await page.getByRole('option',{name:/Find an agent/}).click()
  await expect(page.getByRole('option',{name:/Review changes/})).toBeVisible()
  await page.evaluate(snapshot=>window.mockDesktop.emit('flows:snapshot',snapshot),{
    ...running,sessions:running.sessions.map(s=>({...s,status:'exited'}))
  })
  await expect(page.getByText('No agents running.')).toBeVisible()
  await expect(page.getByRole('option',{name:/Review changes/})).toHaveCount(0)
  await page.getByRole('option',{name:/New session/}).click()
  await expect(page.getByRole('dialog',{name:'New session'})).toBeVisible()
})

for (const [query, name] of [['analytics', 'Tokens by day'], ['help', 'Keyboard shortcuts']]) {
  test('opens ' + name + ' from the command palette', async ({page, launch}) => {
    await launch()
    await page.keyboard.press('Meta+k')
    const input = page.getByRole('combobox', {name:'Search commands and workflows'})
    await input.fill(query)
    await input.press('Enter')
    await expect(page.getByRole('dialog', {name, exact:true})).toBeVisible()
    await expect(page.getByRole('dialog', {name:'Command palette'})).toHaveCount(0)
    if (query === 'analytics') {
      await page.keyboard.press('Meta+w')
      await expect(page.getByRole('dialog', {name, exact:true})).toHaveCount(0)
    }
  })
}

test('pans canvas by holding right button on empty space without opening context menu', async ({ page, launch }) => {
  await launch(running)
  const canvas = page.locator('.canvas canvas')
  const box = (await canvas.boundingBox())!
  const emptyX = box.x + 16
  const emptyY = box.y + 16
  const centerX = box.x + box.width / 2
  const centerY = box.y + box.height / 2

  // Right-button press on the centered node must not enter panning mode.
  await page.mouse.move(centerX, centerY)
  await page.mouse.down({ button: 'right' })
  await expect(canvas).not.toHaveClass(/panning/)
  await page.mouse.up({ button: 'right' })

  // Right-button press & drag on empty space enters panning/grabbing, suppresses contextmenu, and shifts the node.
  await page.mouse.move(emptyX, emptyY)
  await page.mouse.down({ button: 'right' })
  await expect(canvas).toHaveClass(/panning/)
  const prevented = await canvas.evaluate((el, pt) => {
    const ev = new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: pt.x, clientY: pt.y, button: 2 })
    return !el.dispatchEvent(ev)
  }, { x: emptyX, y: emptyY })
  expect(prevented).toBe(true)

  const dx = 180
  const dy = 120
  await page.mouse.move(emptyX + dx, emptyY + dy, { steps: 4 })
  await expect(canvas).toHaveClass(/grabbing/)
  await page.mouse.up({ button: 'right' })
  await expect(canvas).not.toHaveClass(/panning/)

  // Clicking the old node center hits empty space; clicking the shifted position selects the node.
  await page.mouse.click(centerX, centerY)
  await expect(page.getByRole('heading', { name: 'Review changes' })).toHaveCount(0)
  await page.mouse.click(centerX + dx, centerY + dy)
  await expect(page.getByRole('heading', { name: 'Review changes' })).toBeVisible()
})

for (const archive of [false,true]) {
  test('explicitly replaces an installed '+(archive?'archive':'folder')+' from import preview',async ({page,launch})=>{
    await launch()
    await page.evaluate(()=>{
      const app=window.go.main.App, original=app.Request
      app.Request=async(action,payload)=>{
        const pkg={kind:'tool',id:'review',version:'2.0'}
        if(action==='choosePackageFolder'||action==='chooseArchive')return JSON.stringify('/shared/review')
        if(action==='validatePackage')return JSON.stringify({...pkg,valid:true})
        if(action==='previewPackage')return JSON.stringify({...pkg,status:'conflict'})
        if(action==='previewArchive')return JSON.stringify({manifest:{packages:[pkg]},status:'conflict',engine_compatible:true})
        if(action==='replaceArchive'||action==='importPackage'){window.mockDesktop.calls.push({action,args:[payload]});return '{}'}
        return original(action,payload)
      }
    })
    await page.getByRole('button',{name:'Settings',exact:true}).click()
    await page.getByRole('button',{name:'Import…',exact:true}).click()
    const dialog=page.getByRole('dialog',{name:'Import workflow or tool'})
    await dialog.getByRole('button',{name:archive?'Choose .flows file…':'Choose folder…'}).click()
    await dialog.getByRole('button',{name:'Replace',exact:true}).click()
    await expect(dialog).toHaveCount(0)
    const call=await page.evaluate(()=>window.mockDesktop.calls.find(c=>['replaceArchive','importPackage'].includes(c.action)))
    expect(call?.args[0]).toBe(archive?'/shared/review':JSON.stringify({directory:'/shared/review',allow_overwrite:true}))
  })
}

test('offers validation diagnostics and opens the repair agent for the selected package',async({page,launch})=>{
  await launch()
  await page.evaluate(()=>{
    let app=window.go.main.App, original=app.Request
    app.Request=async(action,payload)=>{
      if(action==='choosePackageFolder')return JSON.stringify('/shared/broken tool')
      if(action==='validatePackage')return JSON.stringify({valid:false,importable:false,diagnostics:[{file:'tool.yaml',line:7,message:'Invalid operation'}]})
      if(action==='repairImport'){window.mockDesktop.calls.push({action,args:[payload]});return JSON.stringify({node_id:'repair',attempt_id:'new-attempt'})}
      return original(action,payload)
    }
  })
  await page.getByRole('button',{name:'Settings',exact:true}).click()
  await page.getByRole('button',{name:'Import…',exact:true}).click()
  const dialog=page.getByRole('dialog',{name:'Import workflow or tool'})
  await dialog.getByRole('button',{name:'Choose folder…'}).click()
  await expect(dialog.getByText('tool.yaml:7 Invalid operation')).toBeVisible()
  await dialog.getByRole('button',{name:'Fix with an agent…'}).click()
  await expect(page.getByRole('dialog',{name:'Repair package import'})).toBeVisible()
  const payload=await page.evaluate(()=>window.mockDesktop.calls.find(c=>c.action==='repairImport')?.args[0])
  expect(JSON.parse(String(payload))).toMatchObject({path:'/shared/broken tool',diagnostics:expect.arrayContaining(['tool.yaml:7 Invalid operation'])})
})

test('shows agent status icons in command palette find and clears unread dot after opening and closing chat', async ({ page, launch }) => {
  const snapshot = structuredClone(running)
  snapshot.workspace.nodes = [
    { id: 'node-1', name: 'Review changes', kind: 'session', status: 'running', run_id: 'run-1' },
    { id: 'node-2', name: 'Fix login', kind: 'session', status: 'running', run_id: 'run-2' },
  ]
  snapshot.workspace.attempts = [
    { id: 'attempt-1', node_id: 'node-1', number: 1, status: 'running', started_at: 1_000_000 },
    { id: 'attempt-2', node_id: 'node-2', number: 1, status: 'running', started_at: 1_000_001 },
  ]
  snapshot.sessions = [
    { session_id: 'session-1', attempt_id: 'attempt-1', status: 'running', command: 'claude', work_dir: '/repo', activity: 'working', child: { pid: 42 } },
    { session_id: 'session-2', attempt_id: 'attempt-2', status: 'running', command: 'codex', work_dir: '/repo', activity: 'waiting', waiting_turn: 1, child: { pid: 43 } },
  ]
  await launch(snapshot)

  await page.keyboard.press('Meta+k')
  const palette = page.getByRole('dialog', { name: 'Command palette' })
  const input = palette.getByRole('combobox')
  await input.fill('find')
  await input.press('Enter')

  const workingRow = palette.getByRole('option', { name: /Review changes/ })
  const unreadRow = palette.getByRole('option', { name: /Fix login/ })
  await expect(workingRow.locator('.status-icon.working')).toBeVisible()
  await expect(unreadRow.locator('.status-icon.unread')).toBeVisible()

  await unreadRow.click()
  await expect(palette).toHaveCount(0)
  await expect(page.locator('.terminal-pane, [role="dialog"][aria-label*="Fix login"], .sheet')).toBeVisible()
  await page.keyboard.press('Meta+w')

  await page.keyboard.press('Meta+k')
  await palette.getByRole('combobox').fill('find')
  await palette.getByRole('combobox').press('Enter')
  const readRow = palette.getByRole('option', { name: /Fix login/ })
  await expect(readRow.locator('.status-icon.waiting')).toBeVisible()
  await expect(readRow.locator('.status-icon.unread')).toHaveCount(0)

  const nextTurn = structuredClone(snapshot)
  nextTurn.workspace.cursor = 2
  nextTurn.sessions[1].waiting_turn = 2
  await page.evaluate(data => window.mockDesktop.emit('flows:snapshot', data), nextTurn)
  await expect(readRow.locator('.status-icon.unread')).toBeVisible()
})
