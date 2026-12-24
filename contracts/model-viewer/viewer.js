import { capture, save, connectAndroid } from './export.js';
import * as THREE from 'three';
import { GLTFLoader } from 'three/addons/loaders/GLTFLoader.js';
import { OrbitControls } from 'three/addons/controls/OrbitControls.js';
import { checkGlb } from '@fibe/glb';

const el = selector => document.querySelector(selector);
const stage = el('main');
const status = el('#status');
const fail = () => {
  status.textContent = '3D preview unavailable';
  el('footer').hidden = true;
  stage.replaceChildren();
};

async function show(buffer) {
  checkGlb(new Uint8Array(buffer));
  const manager = new THREE.LoadingManager();
  manager.setURLModifier(url => {
    if (!url.startsWith('blob:')) throw new Error('External resources are disabled');
    return url;
  });
  const {scene: model} = await new GLTFLoader(manager).parseAsync(buffer, '');
  const bounds = new THREE.Box3().setFromObject(model);
  const size = bounds.getSize(new THREE.Vector3());
  const extent = Math.max(size.x,size.y,size.z);
  if (!(extent > 0) || !Number.isFinite(extent)) throw new Error('Invalid bounds');
  model.position.sub(bounds.getCenter(new THREE.Vector3()));
  const scene = new THREE.Scene();
  const pivot = new THREE.Group();
  pivot.add(model);
  pivot.scale.setScalar(2 / extent);
  scene.add(pivot);
  const camera = new THREE.PerspectiveCamera(36, 1, .01, 80);
  const renderer = new THREE.WebGLRenderer({alpha:true,antialias:true});
  renderer.setPixelRatio(Math.min(2, devicePixelRatio));
  renderer.toneMapping = THREE.ACESFilmicToneMapping;
  renderer.toneMappingExposure = 1.15;
  const canvas = renderer.domElement;
  canvas.addEventListener('webglcontextlost', fail, { once:true });
  stage.append(canvas);
  const controls = new OrbitControls(camera, canvas);
  controls.enablePan = false;
  const sky = new THREE.HemisphereLight(0xfffaff,0xd1ccce,1.8);
  const key = new THREE.DirectionalLight(0xffffff,2.4);
  const rim = new THREE.DirectionalLight(0xc9dcff,1.4);
  rim.position.set(-2,3,-4);
  scene.add(sky,key,rim);
  const render = () => renderer.render(scene,camera);
  const presets = [['Studio',0xffffff,3,5,4],['Warm',0xffbe86,-4,2,2],['Rim',0xe8edff,3,4,-4]];
  let light=0;
  function illuminate(){
    const [label,color,x,y,z]=presets[light];
    el('#light').textContent=label;
    key.color.setHex(color);
    key.position.set(x,y,z);
  }
  illuminate();
  el('#light').onclick=()=>{light=(light+1)%presets.length;illuminate();render()};
  let triangles=0;
  const materials=new Map();
  const lines=new THREE.MeshBasicMaterial({wireframe:true,color:matchMedia('(prefers-color-scheme: dark)').matches?0xffdda4:0x15426a});
  model.traverse(o=>{
    if(!o.isMesh)return;
    const g=o.geometry;
    triangles+=Math.floor((g.index ?? g.attributes.position).count/3);
    materials.set(o,o.material);
  });
  let wire=false;
  el('#mesh').onclick=()=>{
    wire=!wire;
    materials.forEach((original,object)=>{object.material=wire?lines:original});
    el('#mesh').setAttribute('aria-pressed',String(wire));
    el('output').textContent=wire ? triangles.toLocaleString()+' triangles' : '';
    render();
  };
  function zoom(factor){
    camera.position.multiplyScalar(factor);
    controls.update();
  }
  el('#zoomIn').onclick=()=>zoom(.8);
  el('#zoomOut').onclick=()=>zoom(1.25);
  controls.addEventListener('change',render);
  const menu = el('#options');
  const toggle = el('#export');
  const cancel = el('#cancel');
  const meter = el('#meter');
  const footer = el('footer');
  let session;
  const setMenu = open => {
    toggle.setAttribute('aria-expanded', String(open));
    menu.hidden = !open;
    if (open) menu.querySelector('button').focus({preventScroll:true});
  };
  toggle.onclick = () => setMenu(menu.hidden);
  document.addEventListener('pointerdown', event => {
    if (!menu.contains(event.target) && !toggle.contains(event.target)) setMenu(false);
  });
  document.addEventListener('keydown', event => {
    if (event.key === 'Escape') {
      if (session && !cancel.hidden) session.abort();
      else if (!menu.hidden) { setMenu(false); toggle.focus({preventScroll:true}); }
    }
  });
  menu.addEventListener('focusout', event => {
    if (event.relatedTarget && !menu.contains(event.relatedTarget) && event.relatedTarget !== toggle) setMenu(false);
  });
  cancel.onclick = () => session?.abort();
  window.addEventListener('pagehide', () => session?.abort());
  let errorTimer;
  menu.onclick = async event => {
    const kind = event.target.closest('button')?.dataset.kind;
    if (!kind || session) return;
    clearTimeout(errorTimer);
    status.textContent = '';
    setMenu(false);
    session = new AbortController();
    const {signal} = session;
    controls.enabled = false;
    footer.hidden = true;
    meter.hidden = false;
    const label = el('#progress');
    const progress = fraction => { label.textContent = 'Exporting ' + Math.floor(fraction*100) + '%'; };
    progress(0);
    cancel.hidden = false;
    cancel.focus({preventScroll:true});
    try {
      const file = await capture(kind, {renderer, camera, scene, controls, stage, progress, signal, native: !!input});
      cancel.hidden = true;
      label.textContent = 'Saving…';
      await save(file, !!input, signal);
    } catch {
      if (!signal.aborted && !renderer.getContext().isContextLost()) {
        status.textContent = 'Could not save. Try again.';
        errorTimer = setTimeout(() => { status.textContent = ''; }, 4500);
      }
    } finally {
      meter.hidden = true;
      session = null;
      controls.enabled = true;
      if (!renderer.getContext().isContextLost()) {
        footer.hidden = false;
        resize();
        toggle.focus({preventScroll:true});
      }
    }
  };
  let initial = true;
  function resize(){
    if (session) return;
    const {clientWidth:w,clientHeight:h}=stage;
    if(!w || !h)return;
    renderer.setSize(w,h,false);
    camera.aspect=w/h;
    camera.updateProjectionMatrix();
    const distance=Math.max(size.y, .94*size.x/camera.aspect, .5*extent, size.z*.65)/extent*3.65 + .35;
    controls.minDistance=.3;
    controls.maxDistance=distance*4;
    if (initial) camera.position.set(.18,.12,1).setLength(distance);
    initial = false;
    controls.update();
    render();
  }
  resize();
  new ResizeObserver(resize).observe(stage);
  status.textContent='';
  el('footer').hidden=false;
}

const input='__FIBE_MODEL__';
if(input){
  window.addEventListener('message', connectAndroid);
  Promise.resolve().then(()=>show(Uint8Array.from(atob(input),c=>c.charCodeAt(0)).buffer)).catch(fail);
}else{
  const receive = event=>{
    if (event.source!==parent || !(event.data instanceof ArrayBuffer)) return;
    removeEventListener('message',receive);
    show(event.data).catch(fail);
  };
  addEventListener('message',receive);
}
