<script lang="ts">
  let { onclose }: { onclose: () => void } = $props()

  const sections = [
    {
      title: 'Workspace',
      shortcuts: [
        ['?', 'Show keyboard shortcuts'],
        ['⌘ N', 'New session'],
        ['⌘ K', 'Search commands, workflows, and running agents'],
        ['⌘ .', 'Open settings'],
        ['⌘ ↵', 'Open selected session terminal'],
      ],
    },
    {
      title: 'Canvas',
      shortcuts: [
        ['↑ ↓ ← →', 'Select nearby node'],
        ['F', 'Fit view'],
        ['Space / Right-drag', 'Pan view'],
        ['⌘ + scroll', 'Zoom view'],
        ['⌘ A', 'Select all nodes'],
        ['⌘ X', 'Remove finished graphs'],
        ['⌘ ⌫', 'Remove selected nodes'],
        ['⇧ R', 'Auto rename selected sessions'],
        ['R', 'Reset selected node positions'],
        ['Esc', 'Clear selection'],
        ['Double-click', 'Open node terminal'],
      ],
    },
    {
      title: 'Terminal',
      shortcuts: [
        ['⌘ W', 'Close terminal'],
        ['⇧ Page Up / Down', 'Scroll terminal history'],
        ['⌘ C', 'Copy selected terminal text'],
      ],
    },
    {
      title: 'Dialogs',
      shortcuts: [
        ['⌘ ↵', 'Create session'],
        ['Esc', 'Close dialog'],
      ],
    },
  ]

  function key(e: KeyboardEvent) {
    if ((e.metaKey && e.key.toLowerCase() === 'w') || e.key === 'Escape' || ((e.key === '?' || (e.key === '/' && e.shiftKey)) && !e.metaKey && !e.ctrlKey && !e.altKey)) {
      e.preventDefault()
      e.stopImmediatePropagation()
      onclose()
    }
  }
</script>

<svelte:window onkeydowncapture={key} />

<div class="overlay" role="presentation" onclick={e => { if (e.target === e.currentTarget) onclose() }}>
  <div class="help" role="dialog" aria-modal="true" aria-label="Keyboard shortcuts" tabindex="-1">
    <header>
      <div>
        <div class="label">REFERENCE</div>
        <h1>Keyboard shortcuts</h1>
      </div>
      <button class="quiet close" aria-label="Close keyboard shortcuts" onclick={onclose}>×</button>
    </header>
    <div class="sections">
      {#each sections as section}
        <section class="group" aria-label={section.title}>
          <h2>{section.title}</h2>
          <dl>
            {#each section.shortcuts as [keys, description]}
              <div class="row">
                <dt>{description}</dt>
                <dd><kbd>{keys}</kbd></dd>
              </div>
            {/each}
          </dl>
        </section>
      {/each}
    </div>
    <footer>Press <kbd>?</kbd> or <kbd>Esc</kbd> to close</footer>
  </div>
</div>

<style>
  .overlay { position: fixed; inset: 0; z-index: 40; display: flex; align-items: center; justify-content: center;
    padding: 24px; background: color-mix(in srgb, var(--bg-solid) 55%, transparent); backdrop-filter: blur(6px); }
  .help { width: min(680px, 100%); max-height: min(720px, 100%); overflow: auto; padding: 22px 24px 16px;
    background: var(--elevated); border: 1px solid var(--border); border-radius: var(--radius); }
  header { display: flex; align-items: center; justify-content: space-between; padding-bottom: 18px; border-bottom: 1px solid var(--border-subtle); }
  h1 { margin-top: 4px; font-size: 18px; font-weight: 600; }
  .close { width: 30px; padding: 0; justify-content: center; font-size: 18px; }
  .sections { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 20px 28px; padding: 20px 0; }
  h2 { margin-bottom: 8px; color: var(--text-3); font: 600 11px var(--mono); letter-spacing: .08em; text-transform: uppercase; }
  dl { display: flex; flex-direction: column; gap: 8px; }
  .row { display: flex; align-items: center; justify-content: space-between; gap: 12px; min-height: 24px; font-size: 12px; }
  dt { color: var(--text-2); }
  dd { flex: none; }
  kbd { display: inline-block; padding: 2px 6px; color: var(--text); background: var(--surface); border: 1px solid var(--border);
    border-radius: 4px; font: 11px var(--mono); white-space: nowrap; }
  footer { padding-top: 12px; border-top: 1px solid var(--border-subtle); color: var(--text-3); font-size: 11px; }
  footer kbd { margin: 0 3px; }
  @media (max-width: 560px) { .sections { grid-template-columns: 1fr; gap: 16px; } .help { padding: 18px; } }
</style>
