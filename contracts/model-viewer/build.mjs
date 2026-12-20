import { build } from 'esbuild';
import { readFile, writeFile } from 'node:fs/promises';

// Bundle the same input checks used by the API without shipping a second validator.
const result = await build({alias:{'@fibe/glb':'../../shared/glb.ts'},entryPoints:['viewer.js'], bundle:true, write:false, minify:true, format:'iife', target:'es2022',legalComments:'inline'});
const licenses = ['three/LICENSE','gifenc/LICENSE.md','mp4-muxer/LICENSE','webm-muxer/LICENSE'];
const license = (await Promise.all(licenses.map(file => readFile('node_modules/'+file,'utf8')))).join('\n');
const page = (await readFile('template.html','utf8')).replace('/* BUNDLE */', () =>
  '/*\n'+license+'*/\n'+result.outputFiles[0].text.replaceAll('\t','  ').replace(/[ \t]+$/gm,'').replaceAll('</script', '<\\/script'));
if(page.split('__FIBE_MODEL__').length!==2) throw Error('Missing model parameter');
await writeFile('../../apps/chat/src/app/chat/ModelPreview.html',page);
