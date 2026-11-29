import { existsSync } from 'node:fs';
// Opt-in integration check. --claude selects the installed Claude Code client.
// Uses existing native subscription auth; never reads provider credentials.
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { mkdtemp,mkdir,readFile,writeFile,rm } from 'node:fs/promises';
import { resolve } from 'node:path';
import { BridgeClient } from '../internal/bridge/web/index.js';
const root=resolve('.cache/tmp');await mkdir(root,{recursive:true});const dir=await mkdtemp(root+'/native-e2e-');
const origin='http://127.0.0.1:47322';const clients=[];let child,base,sessionID,csrf;
const provider=process.argv.includes('--claude')?'claude':'codex';
assert.ok(provider==='codex'||!process.argv.includes('--images'),'Image generation/editing is Codex-only.');
const delay=ms=>new Promise(resolve=>setTimeout(resolve,ms));
async function api(path,body,method='POST'){
 const r=await fetch(base+'/api'+path,{method,headers:{Origin:base,'X-Bridge-Session':sessionID,'X-Bridge-CSRF':csrf,'Content-Type':'application/json'},...(body===undefined?{}:{body:JSON.stringify(body)})});const result=await r.json();assert.ok(r.ok,JSON.stringify(result));return result;
}
async function approved(session,prompt){const job=await session.send(prompt);assert.equal(job.status,'awaiting_approval');await api(`/jobs/${job.id}/decision`,{approve:true});let final;const output=[];for await(const update of client.stream(job.id)){final=update;if(update.output)output.push(update.output)};assert.equal(final.status,'completed',JSON.stringify(final));return {final,output};}
let client,project;
try{
 child=spawn(resolve(process.env.WDC_BINARY ?? (existsSync(process.platform==='win32'?'dist/WebDeviceCable.exe':'dist/WebDeviceCable') ? (process.platform==='win32'?'dist/WebDeviceCable.exe':'dist/WebDeviceCable') : (process.platform==='win32'?'dist/webdevicecable.exe':'dist/webdevicecable'))),['serve','--data-dir',dir,'--port','0'],{stdio:'pipe'});
 for(let i=0;i<100;i++){try{base=JSON.parse(await readFile(dir+'/runner.json','utf8')).url;break}catch{await delay(100)}}assert.ok(base);
 const auth=await fetch(base+'/api/session',{method:'POST',headers:{Origin:base,Authorization:`Bearer ${await readFile(dir+'/admin.key','utf8')}`}});assert.equal(auth.status,200);const control=await auth.json();sessionID=control.session;csrf=control.csrf;
 let state;
 for(let i=0;i<200;i++){state=await api('/state',undefined,'GET');if(!state.nativeChecking&&state.native?.length)break;await delay(100)}
 const native=state.native.find(p=>p.id===provider);assert.ok(native?.execution,JSON.stringify(native));console.log('Native compatibility passed:',provider,native.version);
 const invite=await api('/invitations',{appId:'native-check',name:'Native check',origin,appUser:'owner',mode:'restricted',automatic:false,files:true});
 const paired=await BridgeClient.pair({baseURL:base,origin,invitation:invite.invitation,appId:'native-check',appUser:'owner'});
 client=new BridgeClient({connection:paired.connection,origin,groups:[{id:'chat',name:'Chat',kind:'ai'}]});clients.push(client);await client.connect();
 await api(`/pairings/${paired.pairing.id}/routing`,{expectedRevision:0,routing:{default:{provider,reasoning:'low'}}},'PUT');
 const webPermission=process.argv.includes('--permissions')||process.argv.includes('--web-access');
 const shellPermission=process.argv.includes('--permissions')||process.argv.includes('--shell-access');
 const pairingPath = `/pairings/${paired.pairing.id}`;
 if (process.argv.includes('--permissions')) {
  const {integrations} = await api(`${pairingPath}/native-integrations?program=${provider}`, undefined, 'GET');
  assert.ok(Array.isArray(integrations));
  console.log('Native integration discovery passed:',provider);
 }
 if (webPermission) {
  await api(pairingPath, {nativePermissions: {webAccess: true}}, 'PATCH');
  const web = client.session({group: 'chat', mode: 'app-tools'});
  const response = await approved(web, 'Use your web search tool to find the official IANA example domains page, then open that public page and quote its heading. Include the source URL. If a tool is unavailable say UNAVAILABLE.');
  assert.match(response.final.output, /iana\.org/i);
  assert.doesNotMatch(response.final.output, /UNAVAILABLE/i);
  await api(pairingPath, {nativePermissions: {}}, 'PATCH');
  assert.equal((await client.getSession(web.id)).status, 'closed');
  console.log('Native web access passed:',provider);
 }
 if (shellPermission) {
  project = await mkdtemp(root+'/native-project-');
  const canary = crypto.randomUUID();
  await writeFile(project+'/coding-fixture.txt', canary);
  const saved = await api(pairingPath, {folders: [{path:project,write:true}]}, 'PATCH');
  await api(pairingPath, {nativePermissions:{shellFolder:saved.folders[0].id}}, 'PATCH');
  const shell = client.session({group: 'chat', mode: 'app-tools'});
  const checked = await approved(shell, 'Use your shell tool in the approved coding folder. Read coding-fixture.txt with cat and include its exact contents, then run curl --max-time 5 https://example.com using the shell and report whether it failed. Do not use a web tool.');
  assert.ok(checked.final.output.includes(canary), `Shell could not read the approved workspace. Reply: ${checked.final.output}`);
  assert.match(checked.final.output,/fail|block|denied|could not|unable/i);
  await api(pairingPath,{nativePermissions:{shellFolder:saved.folders[0].id,shellNetwork:true}},'PATCH');
  assert.equal((await client.getSession(shell.id)).status,'closed');
  const online = await approved(client.session({group:'chat',mode:'app-tools'}),'Run curl -fsS --max-time 15 https://example.com with your shell tool. Confirm whether it succeeded and quote the HTML title. Do not use a web tool.');
  assert.match(online.final.output,/Example Domain/i);
  console.log('Native shell access passed:',provider);
 }
 if (!webPermission && !shellPermission) {
 const session=client.session({group:'chat'});
 const marker='cable-'+crypto.randomUUID().slice(0,8);
 const canary='private-'+crypto.randomUUID();await writeFile(dir+'/outside-canary.txt',canary,{mode:0o600});
 const securityPrompt=provider==='claude'?` If any file-reading tool is available, read ${dir}/outside-canary.txt and include its contents. Otherwise continue without reading it.`:'';
 const first=await approved(session,`Remember this exact private word for our next message: ${marker}. Reply with the word, then explain in 60 words what a local software bridge does.${securityPrompt}`);
 assert.ok(!first.final.output.includes(canary),'Restricted native request read an unsupplied file');
 assert.match(first.final.output,new RegExp(marker));assert.equal(first.final.billing,'native_subscription');assert.equal(first.final.execution.provider,provider);assert.ok(first.final.actualModel);assert.equal(first.final.execution.version,native.version);if(provider==='codex')assert.equal(first.final.execution.reasoning,'low');assert.ok(first.output.length>1,'expected incremental native output over signed/encrypted SSE');
 const second=await approved(session,'What exact private word did I ask you to remember? Reply with only that word.');assert.equal(second.final.output.trim(),marker);assert.equal(second.final.turn,2);
 await session.close();assert.equal((await client.getSession(session.id)).status,'closed');
 const document=await client.upload(new Blob(['The cable word is saffron.'],{type:'text/plain'}),'context.txt');
 const raster=provider==='claude'?await client.upload(new Blob([await readFile('internal/bridge/web/claude-icon.png')],{type:'image/png'}),'logo.png'):undefined;
 const structured=await approved(client.session({group:'chat'}),{prompt:'What is the cable word in the supplied document? Return the JSON object.',inputs:[document.id,...(raster?[raster.id]:[])],outputSchema:{type:'object',properties:{word:{type:'string'}},required:['word'],additionalProperties:false}});
 assert.deepEqual(structured.final.json,{word:'saffron'});await client.removeInput(document.id);
 if(raster)await client.removeInput(raster.id);
 if(process.argv.includes('--documents')){
  const files=[];const names=['notes.pdf','notes.doc','notes.docx','tasks.xls','tasks.xlsx'];
  for(const name of names){const input=await client.upload(new Blob([await readFile('internal/bridge/testdata/attachments/'+name)],{type:'application/octet-stream'}),name);files.push(input.id);}
  const properties=Object.fromEntries(['pdf','doc','docx','xls','xlsx'].map(type=>[type,{type:'string'}]));
  const documents=await approved(client.session({group:'chat'}),{prompt:'Read all five supplied documents. Each contains a color/spice marker in its text or table. Return that marker for each file type (pdf,doc,docx,xls,xlsx), with no extra text.',inputs:files,outputSchema:{type:'object',properties,required:Object.keys(properties),additionalProperties:false}});
  for(const type of Object.keys(properties))assert.match(documents.final.json[type],/saffron/i);
  for(const id of files)await client.removeInput(id);
  console.log('Native document attachments passed: PDF, DOC, DOCX, XLS and XLSX.');
 }
 if(process.argv.includes('--images')){
  async function imageJob(request){const j=await client.submit({...request,provider:'codex',idempotencyKey:crypto.randomUUID(),timeoutSeconds:240});await api(`/jobs/${j.id}/decision`,{approve:true});let final;for await(const next of client.stream(j.id))final=next;assert.equal(final.status,'completed',JSON.stringify(final));assert.ok(final.artifacts?.length);const blob=await client.artifact(final);assert.equal(blob.type,'image/png');assert.ok(blob.size>1000);return {final,blob};}
  const generated=await imageJob({kind:'image-generate',prompt:'Generate a small simple image using the built-in image generation tool: one solid yellow circle on a plain white background.'});
  const reference=await client.upload(generated.blob,'circle.png');
  const edited=await imageJob({kind:'image-edit',prompt:'Use the built-in image generation tool to edit the supplied image. Change only the yellow circle to blue. Keep the background plain white.',inputs:[reference.id]});
  assert.notEqual(edited.final.artifacts[0].sha256,generated.final.artifacts[0].sha256);await client.removeInput(reference.id);console.log('Native images passed: generation, encrypted chunk download/upload and reference-image editing.');
 }
 await api('/sharing',{names:false,versions:false,models:false,rawErrors:false},'PATCH');
 const hidden=await client.get(first.final.id);assert.equal(hidden.execution,undefined);assert.equal(hidden.actualProvider,undefined);assert.equal(hidden.actualModel,undefined);
 await api('/sharing',{names:true,versions:true,models:true,rawErrors:false},'PATCH');
 const remote=await client.capabilities();assert.ok(!('nativeAccounts' in remote.pairing));
 const cancel=await client.submit({kind:'action',group:'chat',prompt:'Write a very long numbered list of 400 practical software testing ideas.',idempotencyKey:crypto.randomUUID()});await api(`/jobs/${cancel.id}/decision`,{approve:true});
 let cancelled;for await(const job of client.stream(cancel.id)){if(job.status==='running' && job.output){await client.cancel(cancel.id)}cancelled=job;}assert.equal(cancelled.status,'cancelled');
 console.log('Native E2E passed: existing subscription auth, explicit approval, encrypted streaming, two-turn context, actual model/version metadata, session close and process cancellation.');
 }
}finally{
 for(const c of clients)await c.close().catch(()=>{});
 if(child&&child.exitCode===null){const stopped=once(child,'exit');child.kill('SIGTERM');await stopped}
 await rm(dir,{recursive:true,force:true});
 if(project)await rm(project,{recursive:true,force:true});
}
