<script lang="ts">
 import {request} from './workspace'
 let {onimport}:{onimport:()=>Promise<void>}=$props()
 type Package = {kind:string; id:string; version:string}
 type Validation = {valid:boolean; importable?:boolean; diagnostics?:{file?:string;line?:number;column?:number;message:string}[]}
 type Archive = {manifest:{entry_id:string;packages:Package[]}; engine_compatible:boolean; status:string}
 let dialog:HTMLDialogElement
 let path=$state(''), archive=$state(false), busy=$state(false), error=$state(''), status=$state('')
 let packages=$state<Package[]>([]), diagnostics=$state<string[]>([])
 function open(){
  path='';error='';packages=[];diagnostics=[];status=''
  dialog.showModal()
 }
 async function choose(file:boolean){
  if(busy)return
  busy=true
  try{
   const selected=await request<string>(file?'chooseArchive':'choosePackageFolder')
   if(!selected)return
   path=selected;archive=file;packages=[];diagnostics=[];error=''
   if(file){
    const preview=await request<Archive>('previewArchive',path)
    if(!preview.engine_compatible)throw new Error('This archive requires a different Flows engine version.')
    if(preview.status==='conflict')throw new Error('A package in this archive conflicts with an installed package.')
    packages=preview.manifest.packages
   }else{
    const body=JSON.stringify({directory:path})
    const validation=await request<Validation & Package>('validatePackage',body)
    diagnostics=(validation.diagnostics??[]).map(d=>[d.file,d.line,d.column].filter(Boolean).join(':')+' '+d.message)
    if(!(validation.importable??validation.valid))throw new Error('Package validation failed.')
    const preview=await request<{status:string;version:string}>('previewPackage',body)
    if(preview.status==='conflict')throw new Error('An installed package with this ID has different contents.')
    packages=[{kind:validation.kind,id:validation.id,version:preview.version}]
   }
  }catch(e){error=String(e);packages=[]}finally{busy=false}
 }
 async function confirm(){
  if(busy||error||!packages.length)return
  busy=true
  try{
   await request(archive?'importArchive':'importPackage',archive?path:JSON.stringify({directory:path}))
   status='Imported '+packages.map(p=>p.id).join(', ')
   dialog.close()
   await onimport()
  }catch(e){error=String(e)}finally{busy=false}
 }
</script>

<button onclick={open}>Import…</button>
{#if status}<p role="status">{status}</p>{/if}
<dialog bind:this={dialog} aria-labelledby="import-title" oncancel={e=>{if(busy)e.preventDefault()}}>
 <h3 id="import-title">Import workflow or tool</h3>
 {#if path}<p class="path">{path}</p>{/if}
 {#if error}<p role="alert">{error}</p>{/if}
 {#if diagnostics.length}<ul>{#each diagnostics as message}<li>{message}</li>{/each}</ul>{/if}
 {#if packages.length}<ul>{#each packages as pkg}<li>{pkg.kind} · {pkg.id} · {pkg.version}</li>{/each}</ul>{/if}
 {#if busy}<p role="status">Working…</p>{/if}
 <div class="actions">
  {#if !packages.length||error}
   <button disabled={busy} onclick={()=>choose(false)}>Choose folder…</button>
   <button disabled={busy} onclick={()=>choose(true)}>Choose .flows file…</button>
  {/if}
  <button disabled={busy} onclick={()=>dialog.close()}>Cancel</button>
  {#if packages.length&&!error}<button class="primary" disabled={busy} onclick={confirm}>Import</button>{/if}
 </div>
</dialog>
<style>
 dialog{width:min(440px,90vw);max-height:80vh;overflow:auto;margin:auto;padding:20px;background:var(--elevated);color:var(--text);border:1px solid var(--border);border-radius:var(--radius)}
 dialog::backdrop{background:#08090c99}h3{margin:0 0 12px}.path,li,[role="alert"]{overflow-wrap:anywhere}.path,p[role="status"]{font-size:12px;color:var(--text-2)}[role="alert"]{color:var(--danger)}ul{padding-left:20px}.actions{display:flex;flex-wrap:wrap;justify-content:flex-end;gap:8px;margin-top:16px}
</style>
