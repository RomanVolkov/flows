<script lang="ts">
 import {request, type LibraryEntry, type LibrarySnapshot} from './workspace'
 import {configureTerminal} from './theme'
 import PackageImport from './PackageImport.svelte'
 import WorkflowInputs from './WorkflowInputs.svelte'
 import {coerceWorkflowInputs} from './workflow'
 let {open=$bindable(false),onwelcome,onrepair}:{open?:boolean;onwelcome:()=>void;onrepair:(node:string,attempt:string)=>void}=$props()
 let value=$state<any>(), available=$state<{id:string;version:string}[]>([])
 let appVersion=$state('')
 let entries=$state<LibraryEntry[]>([])
 let exportID=$state(''), exportedPath=$state('')
 async function repairPackage(path:string,diagnostics:string[]){
  const result=await request<{node_id:string;attempt_id:string}>('repairImport',JSON.stringify({request_id:crypto.randomUUID(),path,diagnostics}))
  close()
  onrepair(result.node_id,result.attempt_id)
 }
 async function repairInstalled(entry:LibraryEntry){
  busy=true;error=''
  try{await repairPackage(entry.path,(entry.diagnostics??[]).map(d=>[d.file,d.message].filter(Boolean).join(' ')))}
  catch(e){error=String(e)}finally{busy=false}
 }
 async function exportWorkflow(){
  busy=true;error='';exportedPath=''
  try{exportedPath=await request<string>('exportArchive',exportID)}catch(e){error=String(e)}finally{busy=false}
 }
 const packageIssues=$derived(entries.filter(entry=>entry.status==='invalid'||entry.status==='preparing'))
 let libraryRefresh=0
 let error=$state(''), busy=$state(false)
 let section=$state<'general'|'environment'|'schedules'>('general')
 let environmentNames=$state<string[]>([]), environmentName=$state(''), environmentValue=$state('')
 let workflows=$state<any[]>([]), schedules=$state<any[]>([]), scheduleWorkflow=$state(''), scheduleCron=$state('0 9 * * 1-5'), scheduleTimezone=$state('Local'), scheduleValues=$state<Record<string,unknown>>({})
 const scheduleDefinition=$derived(workflows.find(w=>w.id===scheduleWorkflow))
 async function refreshLibrary(){
  const refresh=++libraryRefresh
  try{
   const library=await request<LibrarySnapshot>('library')
   if(refresh===libraryRefresh)entries=[...(library.entries??[]),...(library.malformed??[])]
  }catch(e){if(refresh===libraryRefresh)error=String(e)}
 }
 async function load(){
  try{
   const [settings,harnesses,workflowResult,scheduleResult,environmentResult,version]=await Promise.all([
    request<any>('settings'),request<{id:string;version:string}[]>('harnesses'),request<{workflows:any[]}>('workflows'),request<any[]>('schedules'),request<{names:string[]}>('environment'),window.go.main.App.Version?.()??Promise.resolve('dev'),
   ])
   value=settings;available=harnesses;workflows=workflowResult.workflows??[];schedules=scheduleResult??[];environmentNames=environmentResult.names??[];appVersion=version
   if(!scheduleWorkflow&&workflows.length)chooseScheduleWorkflow(workflows[0].id)
   await refreshLibrary()
   if(value.terminal.font_family==='Iosevka Mono')value.terminal.font_family='IosevkaTerm Nerd Font Mono'
   configureTerminal(value.terminal);error=''
  }catch(e){error=String(e)}
 }
 async function selectHarness(id:string){if(!value||busy||value.default_harness===id)return;busy=true;error='';try{value=await request('saveSettings',JSON.stringify({expected_revision:value.revision,settings:{...value,default_harness:id}}));configureTerminal(value.terminal)}catch(e){error=String(e)}finally{busy=false}}
 function previewOpacity(){if(value)configureTerminal(value.terminal)}
 async function saveOpacity(){if(!value||busy)return;busy=true;error='';try{value=await request('saveSettings',JSON.stringify({expected_revision:value.revision,settings:value}));configureTerminal(value.terminal)}catch(e){error=String(e);void load()}finally{busy=false}}
 async function savePreferences(){if(!value||busy)return;busy=true;error='';try{value=await request('saveSettings',JSON.stringify({expected_revision:value.revision,settings:value}))}catch(e){error=String(e);void load()}finally{busy=false}}
 function chooseScheduleWorkflow(id:string){scheduleWorkflow=id;scheduleValues=Object.fromEntries((workflows.find(w=>w.id===id)?.form.fields??[]).map((field:any)=>[field.name,field.default]))}
 async function addSchedule(){if(!scheduleDefinition||busy)return;const result=coerceWorkflowInputs(scheduleDefinition.form.fields,scheduleValues);if(Object.keys(result.errors).length){error=Object.entries(result.errors).map(([k,v])=>`${k}: ${v}`).join(' · ');return}busy=true;error='';try{await request('putSchedule',JSON.stringify({workflow_id:scheduleWorkflow,cron:scheduleCron,timezone:scheduleTimezone,input_bindings:result.inputs,enabled:true}));schedules=await request<any[]>('schedules')}catch(e){error=String(e)}finally{busy=false}}
 async function removeSchedule(id:string){if(busy)return;busy=true;error='';try{await request('deleteSchedule',id);schedules=await request<any[]>('schedules')}catch(e){error=String(e)}finally{busy=false}}
 async function saveEnvironment(){if(busy||!environmentName.trim()||!environmentValue)return;busy=true;error='';try{await request('saveEnvironment',JSON.stringify({name:environmentName.trim(),value:environmentValue}));environmentNames=(await request<{names:string[]}>('environment')).names??[];environmentName='';environmentValue=''}catch(e){error=String(e)}finally{busy=false}}
 async function removeEnvironment(name:string){if(busy)return;busy=true;error='';try{await request('deleteEnvironment',name);environmentNames=environmentNames.filter(item=>item!==name)}catch(e){error=String(e)}finally{busy=false}}
 $effect(() => {
   if (!open) return
   void load()
   const timer = window.setInterval(refreshLibrary, 2500)
   return () => {clearInterval(timer);libraryRefresh++}
 })
 function close(){open=false}
 function toggle(){open=!open}
 function key(e:KeyboardEvent){
  if(!open||document.querySelector('dialog[open]'))return
  if(e.metaKey&&e.key.toLowerCase()==='w'){e.preventDefault();e.stopImmediatePropagation();close();return}
  if(e.key==='Escape'){e.preventDefault();close()}
 }
 async function openFolder(kind:string){try{await window.go.main.App.OpenLibrary(kind)}catch(e){error=String(e)}}
 const count=(kind:string)=>entries.filter(x=>x.kind===kind).length
</script>
<svelte:window onkeydowncapture={key}/>
<div class="settings"><button class="quiet gear" onclick={toggle} title="Settings" aria-label="Settings"><svg viewBox="0 0 24 24" width="16" height="16" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><circle cx="12" cy="12" r="3"/><path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 1 1-2.83 2.83l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 1 1-4 0v-.09A1.65 1.65 0 0 0 9 19.4a1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 1 1-2.83-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 1 1 0-4h.09A1.65 1.65 0 0 0 4.6 9a1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 1 1 2.83-2.83l.06.06a1.65 1.65 0 0 0 1.82.33H9a1.65 1.65 0 0 0 1-1.51V3a2 2 0 1 1 4 0v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 1 1 2.83 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9a1.65 1.65 0 0 0 1.51 1H21a2 2 0 1 1 0 4h-.09a1.65 1.65 0 0 0-1.51 1Z"/></svg></button>
{#if open}<button class="scrim" aria-label="Close settings" onclick={close}></button><div class="pop" role="dialog" aria-modal="true" aria-label="Settings" tabindex="-1">
 <header class="modal-head"><div><h2>Settings</h2><p>Configure Flows for this machine. <span class="app-version">Version {appVersion||'dev'}</span></p></div><button class="close" aria-label="Close settings" onclick={close}>×</button></header>
 <div class="modal-body"><nav class="sections" aria-label="Settings sections">
  <button class:active={section==='general'} onclick={()=>section='general'}><strong>General</strong><small>Agents, terminal, library</small></button>
  <button class:active={section==='environment'} onclick={()=>section='environment'}><strong>Environment</strong><small>Variables for agents and tools</small></button>
  <button class:active={section==='schedules'} onclick={()=>section='schedules'}><strong>Scheduled workflows</strong><small>Recurring runs and inputs</small></button>
 </nav><main class="settings-content">
 {#if section==='general'}
  {#if value}
   <section><h3>Agents</h3><p class="hint">Agents run without per-action approval and can change files and execute commands. Flows detects the agents installed on this machine.</p>
   {#if available.length}<div class="tabs">{#each available as item}<button class:on={item.id===value.default_harness} disabled={busy} title={item.version} onclick={()=>selectHarness(item.id)}>{item.id}</button>{/each}</div>{:else}<p class="hint">No supported agents were found.</p>{/if}</section>
   <section><h3>Session names</h3><div class="notification-options"><label><input type="checkbox" bind:checked={value.auto_rename} disabled={busy} onchange={savePreferences}/> Automatically name manually created agent sessions</label></div><p class="hint">Name the session after the second reply, or 15 minutes after the first reply.</p></section>
   <section><h3>Terminal</h3><label class="opacity">Background opacity <span class="mono">{Math.round(value.terminal.opacity*100)}%</span><input type="range" min="0.45" max="1" step="0.05" bind:value={value.terminal.opacity} disabled={busy} oninput={previewOpacity} onchange={saveOpacity}/></label></section>
   <section><h3>Notifications</h3><p class="hint">Show workflow notifications as macOS notifications from Flows.</p><div class="notification-options"><label><input type="checkbox" bind:checked={value.notifications.enabled} disabled={busy} onchange={savePreferences}/> Enable notifications</label><label><input type="checkbox" bind:checked={value.notifications.desktop_alerts} disabled={busy||!value.notifications.enabled} onchange={savePreferences}/> Desktop alerts</label><label><input type="checkbox" bind:checked={value.notifications.sound} disabled={busy||!value.notifications.enabled||!value.notifications.desktop_alerts} onchange={savePreferences}/> Play sound</label></div></section>
   <section><h3>Workflows and tools</h3><p class="hint">Changes in these folders are picked up without restarting Flows.</p>
   <div class="library-row"><span>Workflows <span class="count mono">{count('workflow')}</span></span><button class="folder" onclick={()=>openFolder('workflows')}>Open folder</button></div>
   <div class="library-row"><span>Tools <span class="count mono">{count('tool')}</span></span><button class="folder" onclick={()=>openFolder('tools')}>Open folder</button></div>
   <label for="export-workflow">Workflow to export</label>
   <div class="library-row"><select id="export-workflow" bind:value={exportID} onchange={()=>exportedPath=''}><option value="">Select a workflow</option>{#each entries.filter(e=>e.kind==='workflow'&&e.status==='ready') as item}<option value={item.id}>{item.id} · {item.version}</option>{/each}</select>
   <button class="folder" disabled={busy||!exportID} onclick={exportWorkflow}>Export .flows…</button></div>
   <PackageImport onimport={refreshLibrary} onrepair={repairPackage}/>
   {#if exportedPath}<p role="status" class="hint">Saved to {exportedPath}</p>{/if}
   {#if packageIssues.length}<ul class="package-issues" aria-label="Package preparation">{#each packageIssues as entry (entry.path)}<li><span class="mono">{entry.id}</span> <span class="hint">{entry.kind} · {entry.status==='preparing'?'Preparing…':'Invalid'}</span>{#if entry.diagnostics?.length}<ul>{#each entry.diagnostics as diagnostic}<li class="error">{diagnostic.message}</li>{/each}</ul>{#if entry.status==='invalid'}<button disabled={busy} onclick={()=>repairInstalled(entry)}>Fix with an agent…</button>{/if}{/if}</li>{/each}</ul>{/if}</section>
  {/if}
  <section><button onclick={onwelcome}>Show welcome guide again</button></section>
 {:else if section==='environment'}
  <section><h3>Flows environment</h3><p class="hint">Values are stored in your macOS login Keychain and passed to agents and workflow tools launched by Flows. Changes apply to new runs.</p>
   {#if environmentNames.length}<div class="env-list" aria-label="Stored environment variables">{#each environmentNames as name (name)}<div class="env-item"><span class="mono">{name}</span><span class="env-secret" aria-label="Stored value">••••••••</span><button class="folder" disabled={busy} onclick={()=>removeEnvironment(name)}>Remove</button></div>{/each}</div>{:else}<p class="hint">No stored environment variables.</p>{/if}
   <div class="env-form"><label>Variable name<input class="mono" bind:value={environmentName} placeholder="ENVIRONMENT_VARIABLE" autocomplete="off" spellcheck="false"/></label><label>Value<input type="password" bind:value={environmentValue} placeholder="Secret value" autocomplete="new-password"/></label><button class="schedule-add" disabled={busy||!environmentName.trim()||!environmentValue} onclick={saveEnvironment}>Save variable</button></div>
  </section>
 {:else}
  <section><h3>Scheduled workflows</h3><p class="hint">Run a workflow on a cron schedule with saved input values.</p>
   {#if workflows.length}
    <label class="schedule-field">Workflow<select value={scheduleWorkflow} onchange={e=>chooseScheduleWorkflow(e.currentTarget.value)}>{#each workflows as flow (flow.id)}<option value={flow.id}>{flow.id}</option>{/each}</select></label>
    {#if scheduleDefinition}<WorkflowInputs fields={scheduleDefinition.form.fields} values={scheduleValues} errors={{}} history={[]} onchange={(name,value)=>{scheduleValues[name]=value}}/>{/if}
    <div class="schedule-row"><label>Cron<input class="mono" bind:value={scheduleCron} placeholder="0 9 * * 1-5"/></label><label>Time zone<input bind:value={scheduleTimezone} placeholder="Local or Europe/Berlin"/></label></div>
    <button class="schedule-add" disabled={busy} onclick={addSchedule}>Add schedule</button>
   {:else}<p class="hint">Import a valid workflow to schedule it.</p>{/if}
  </section>
  <section><h3>Active schedules</h3>{#if schedules.length}{#each schedules as item (item.schedule.id)}<div class="schedule-existing"><span><strong>{item.schedule.workflow_id}</strong><small>{item.view.plain_language} · next {item.view.next_tick_utc??'unknown'} · {item.schedule.enabled?'enabled':'disabled'}</small></span><button class="folder" disabled={busy} onclick={()=>removeSchedule(item.schedule.id)}>Remove</button></div>{/each}{:else}<p class="hint">No schedules yet.</p>{/if}</section>
 {/if}
 {#if error}<p class="error mono">{error}</p>{/if}
 </main></div>
</div>{/if}</div>
<style>

  .settings { position: relative; --wails-draggable: no-drag; }
  .gear { width: 30px; padding: 0; justify-content: center; }
  .scrim { position: fixed; inset: 0; z-index: 29; height: auto; padding: 0; border: none; background: #08090c99; backdrop-filter: blur(3px); cursor: default; }
  .scrim:hover { background: #08090c99; }
  .pop { position: fixed; left: 50%; top: 50%; transform: translate(-50%,-50%); z-index: 30; width: min(820px,calc(100vw - 40px)); height: min(690px,calc(100vh - 40px)); overflow: hidden;
    background: var(--elevated); border: 1px solid var(--border); border-radius: var(--radius); font-size: 13px; }
.modal-head{height:64px;display:flex;align-items:center;justify-content:space-between;padding:0 20px;border-bottom:1px solid var(--border)}.modal-head h2{margin:0;font-size:16px}.modal-head p{margin:3px 0 0;color:var(--text-3);font-size:12px}.app-version{margin-left:8px;font:11px var(--mono);color:var(--text-2)}.close{width:28px;height:28px;padding:0;justify-content:center;font-size:19px}
.modal-body{height:calc(100% - 64px);display:grid;grid-template-columns:205px 1fr;min-height:0}.sections{display:flex;flex-direction:column;gap:8px;padding:12px;border-right:1px solid var(--border);background:color-mix(in srgb,var(--surface) 45%,transparent)}.sections button{width:100%;min-width:0;height:auto;min-height:58px;display:flex;flex-direction:column;align-items:flex-start;justify-content:center;gap:5px;padding:10px;text-align:left;white-space:normal;line-height:1.35;background:transparent;border-color:transparent}.sections button strong,.sections button small{display:block;max-width:100%;overflow-wrap:anywhere}.sections button.active{background:var(--surface);border-color:var(--border);color:var(--accent)}.sections small{font-size:11px;color:var(--text-3)}.settings-content{padding:20px 24px;overflow:auto}.settings-content section+section{margin-top:26px;padding-top:20px;border-top:1px solid var(--border)}.settings-content section h3{margin:0 0 7px;font-size:14px}
.hint{color:var(--text-3);font-size:12px;margin:4px 0 10px}.count{color:var(--text-3)}
.tabs{display:flex;gap:4px;margin-top:8px}.tabs button{height:26px;padding:0 10px;flex:1;justify-content:center;white-space:nowrap;text-transform:none;letter-spacing:0}.tabs button.on{color:var(--accent);border-color:color-mix(in srgb,var(--accent) 55%,var(--border))}
.library-row{display:flex;align-items:center;justify-content:space-between;padding:5px 0;color:var(--text-2)}.count{margin-left:6px}.folder{font-size:11px;padding:4px 8px}.error{color:var(--danger);overflow-wrap:anywhere}
.notification-options{display:grid;gap:8px}.notification-options label{display:flex;align-items:center;gap:8px;color:var(--text-2);font-size:12px}.notification-options input{accent-color:var(--accent)}
.package-issues{padding-left:18px;max-height:220px;overflow:auto}.package-issues ul{padding-left:16px}.package-issues li{margin:5px 0}
.opacity{display:grid;grid-template-columns:1fr auto;gap:8px;align-items:center;margin-top:8px;color:var(--text-2);font-size:12px}.opacity input{grid-column:1/-1;width:100%;accent-color:var(--accent)}
.schedule-field{display:grid;gap:5px;margin:8px 0;color:var(--text-2);font-size:12px}.schedule-field select,.schedule-row input{height:28px;padding:0 7px;border:1px solid var(--border);border-radius:5px;background:var(--surface);color:var(--text);font:inherit}.schedule-row{display:grid;grid-template-columns:1fr 1fr;gap:7px;margin-top:8px}.schedule-row label{display:grid;gap:5px;color:var(--text-2);font-size:12px}.schedule-add{margin-top:8px}.schedule-existing{display:flex;justify-content:space-between;align-items:center;padding:10px 0;border-top:1px solid var(--border)}.schedule-existing span{display:grid;gap:4px}.schedule-existing small{color:var(--text-3);font-size:11px}
.env-list{display:grid;gap:6px;margin:14px 0}.env-item{display:grid;grid-template-columns:1fr auto auto;align-items:center;gap:12px;padding:8px 10px;border:1px solid var(--border);border-radius:5px;background:var(--surface)}.env-secret{color:var(--text-3);letter-spacing:.12em}.env-form{display:grid;gap:10px;margin-top:18px}.env-form label{display:grid;gap:5px;color:var(--text-2);font-size:12px}.env-form input{height:30px;padding:0 8px;border:1px solid var(--border);border-radius:5px;background:var(--surface);color:var(--text);font:inherit}
@media(max-width:620px){.pop{width:calc(100vw - 20px);height:calc(100vh - 20px)}.modal-body{grid-template-columns:145px 1fr}.sections{padding:7px}.sections button{padding:8px}.settings-content{padding:14px}.schedule-row{grid-template-columns:1fr}}
</style>
