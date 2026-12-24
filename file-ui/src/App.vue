<script setup lang="ts">
import {computed,nextTick,onMounted,onUnmounted,ref,watch} from 'vue'
import {Folder,Film,Image,Music,FileText,Paperclip,Search,ArrowLeft,ChevronRight,Sun,Moon,Pencil,Check,X,Trash2,LoaderCircle,ArrowUp,ArrowDown,Home,RefreshCw,TriangleAlert,HardDrive,LogIn,FolderSearch} from 'lucide-vue-next'
type Entry={name:string;path:string;isDir:boolean;size:number;modified:string}
const entries=ref<Entry[]>([]),path=ref('/'),search=ref(''),appliedSearch=ref(''),scope=ref('current'),sort=ref('name'),order=ref('asc'),loading=ref(false),error=ref(''),edit=ref(''),editName=ref(''),saving=ref(false),deleting=ref(false),target=ref<Entry|null>(null),dialog=ref<HTMLDialogElement|null>(null),auth=ref(true)
const dark=ref((localStorage.getItem('woniu4k-theme')||localStorage.getItem('files-theme')||(matchMedia('(prefers-color-scheme: light)').matches?'light':'dark'))!=='light'),toast=ref({text:'',bad:false}),editInput=ref<HTMLInputElement[]>([])
let timer:ReturnType<typeof setTimeout>,toastTimer:ReturnType<typeof setTimeout>,controller:AbortController|undefined,sequence=0,lastFocus:HTMLElement|null=null
watch(dark,v=>{document.documentElement.classList.toggle('dark',v);document.documentElement.dataset.theme=v?'dark':'light';localStorage.setItem('woniu4k-theme',v?'dark':'light');localStorage.setItem('files-theme',v?'dark':'light')},{immediate:true})
const crumbs=computed(()=>path.value.split('/').filter(Boolean).map((name,i,all)=>({name,path:'/'+all.slice(0,i+1).join('/')})))
const folderCount=computed(()=>entries.value.filter(x=>x.isDir).length)
const busy=computed(()=>saving.value||deleting.value)
function notify(text:string,bad=false){clearTimeout(toastTimer);toast.value={text,bad};toastTimer=setTimeout(()=>toast.value.text='',5000)}
async function api(url:string,method='GET',body?:unknown,signal?:AbortSignal){
 const response=await fetch(url,{method,headers:{'Content-Type':'application/json','X-Emby-Token':sessionStorage.getItem('token')||''},body:body===undefined?undefined:JSON.stringify(body),signal})
 const data=await response.json();if(!response.ok)throw Error(data.error||`HTTP ${response.status}`);return data
}
async function load(){
 controller?.abort();controller=new AbortController();const id=++sequence;loading.value=true;error.value='';edit.value=''
 try {const params=new URLSearchParams({path:path.value,search:search.value.trim(),scope:scope.value,sort:sort.value,order:order.value});const data=await api('/api/files?'+params,'GET',undefined,controller.signal);if(id===sequence){entries.value=data.entries;appliedSearch.value=search.value.trim()}}
 catch(e){if(id===sequence&&(e as Error).name!=='AbortError'){error.value=(e as Error).message;entries.value=[]}}
 finally{if(id===sequence)loading.value=false}
}
watch(search,()=>{clearTimeout(timer);timer=setTimeout(load,300)})
watch([scope,sort,order],()=>{clearTimeout(timer);load()})
async function navigate(next:string){if(busy.value)return;clearTimeout(timer);path.value=next;await load()}
function up(){navigate(path.value.substring(0,path.value.lastIndexOf('/'))||'/')}
function sortBy(key:string){if(sort.value===key)order.value=order.value==='asc'?'desc':'asc';else{sort.value=key;order.value='asc'}}
function parts(name:string){const term=appliedSearch.value.toLocaleLowerCase();if(!term)return[{text:name,hit:false}];const result:{text:string;hit:boolean}[]=[];const lower=name.toLocaleLowerCase();let start=0,i:number;while((i=lower.indexOf(term,start))>=0){if(i>start)result.push({text:name.slice(start,i),hit:false});result.push({text:name.slice(i,i+term.length),hit:true});start=i+term.length}if(start<name.length)result.push({text:name.slice(start),hit:false});return result}
function icon(e:Entry){if(e.isDir)return Folder;const ext=e.name.split('.').pop()?.toLowerCase()||'';if(['mp4','mkv','avi','mov','ts','webm','strm'].includes(ext))return Film;if(['jpg','jpeg','png','webp','gif','svg','avif'].includes(ext))return Image;if(['mp3','flac','wav','aac','m4a','ogg'].includes(ext))return Music;if(['txt','md','pdf','doc','docx','nfo','srt','json','xml'].includes(ext))return FileText;return Paperclip}
function size(n:number){if(n<1024)return n+' B';const units=['KB','MB','GB','TB'];let i=-1;do{n/=1024;i++}while(n>=1024&&i<3);return n.toFixed(1)+' '+units[i]}
function modified(s:string){return new Intl.DateTimeFormat('zh-CN',{dateStyle:'medium',timeStyle:'short'}).format(new Date(s))}
async function rename(e:Entry){edit.value=e.path;editName.value=e.name;await nextTick();editInput.value?.[0]?.focus();editInput.value?.[0]?.select()}
async function save(e:Entry){if(saving.value)return;const name=editName.value.trim();if(!name||/[\/\\:*?"<>|\x00-\x1f]/.test(name)||['.','..'].includes(name)){notify('重命名失败：名称不能为空或包含非法字符',true);return}if(name===e.name){edit.value='';return}
 saving.value=true;try{await api('/api/files/rename','POST',{oldPath:e.path,newPath:e.path.substring(0,e.path.lastIndexOf('/')+1)+name});await load();notify('重命名成功')}catch(err){notify('重命名失败：'+(err as Error).message,true)}finally{saving.value=false}}
function askDelete(e:Entry){target.value=e;lastFocus=document.activeElement as HTMLElement;dialog.value?.showModal()}
function closeDelete(){if(deleting.value)return;dialog.value?.close();target.value=null;lastFocus?.focus()}
async function remove(){if(!target.value||deleting.value)return;deleting.value=true;try{await api('/api/files','DELETE',{paths:[target.value.path]});deleting.value=false;closeDelete();await load();notify('删除成功')}catch(err){notify('删除失败：'+(err as Error).message,true);await load()}finally{deleting.value=false}}
onMounted(async()=>{try{const user=await api('/Users/Me');auth.value=!!user.Policy?.IsAdministrator;if(auth.value)await load()}catch{auth.value=false}})
onUnmounted(()=>{clearTimeout(timer);clearTimeout(toastTimer);controller?.abort()})
</script>

<template>
<div class="fbz-shell">
<header class="fbz-top">
 <div class="fbz-top-inner">
  <a href="/#admin" class="fbz-icon-btn" title="返回后台管理" aria-label="返回后台管理"><ArrowLeft/></a>
  <div class="fbz-brand"><span class="fbz-brand-logo"><Folder/></span><div><h1>文件管理</h1><p>woniu4k · OPS Files</p></div></div>
  <button class="fbz-icon-btn" :title="dark?'切换浅色主题':'切换深色主题'" :aria-label="dark?'切换浅色主题':'切换深色主题'" @click="dark=!dark"><Sun v-if="dark"/><Moon v-else/></button>
  <div v-if="auth" class="fbz-search">
   <Search/><input v-model="search" :disabled="busy" aria-label="搜索文件或文件夹" placeholder="搜索文件或文件夹…" type="search"/>
   <button v-if="search" class="fbz-icon-btn" title="清空搜索" aria-label="清空搜索" :disabled="busy" @click="search='' "><X/></button>
   <select v-model="scope" :disabled="busy" class="fbz-scope" aria-label="搜索范围"><option value="current">当前目录</option><option value="global">全局搜索</option></select>
  </div>
 </div>
</header>
<main class="fbz-main">
 <div v-if="!auth" class="fbz-auth-card"><span class="fbz-auth-ic"><LogIn/></span><h2>需要管理员登录</h2><p>请使用影库管理员账号登录后打开文件管理。</p><a href="/" class="fbz-btn is-primary">返回登录</a></div>
 <template v-else>
 <div class="fbz-head">
  <div class="fbz-head-text"><h2>{{search?'搜索文件':'我的文件'}}</h2><p>{{entries.length}} 个项目<span v-if="!search"> · {{folderCount}} 个文件夹</span></p></div>
  <div class="fbz-head-meta"><HardDrive/><span>媒体目录</span></div>
 </div>
 <section class="fbz-card fbz-list-card">
  <div class="fbz-toolbar">
   <button class="fbz-icon-btn" title="返回上级" aria-label="返回上级" :disabled="path==='/'||busy" @click="up"><ArrowLeft/></button>
   <nav aria-label="路径导航" class="fbz-crumbs"><button class="fbz-crumb is-home" title="媒体根目录" aria-label="媒体根目录" :disabled="busy" @click="navigate('/')"><Home/></button><template v-for="c in crumbs" :key="c.path"><ChevronRight/><button :disabled="busy" class="fbz-crumb" @click="navigate(c.path)">{{c.name}}</button></template></nav>
   <button class="fbz-icon-btn" title="刷新列表" aria-label="刷新列表" :disabled="busy||loading" @click="load"><RefreshCw :class="{'animate-spin':loading}"/></button>
  </div>
  <div v-if="error" role="alert" class="fbz-error">{{error}}</div>
  <div class="fbz-table-wrap" :aria-busy="loading">
  <table class="fbz-table"><thead><tr>
   <th :aria-sort="sort==='name'?(order==='asc'?'ascending':'descending'):'none'"><button :disabled="busy" @click="sortBy('name')">名称<component v-if="sort==='name'" :is="order==='asc'?ArrowUp:ArrowDown"/></button></th>
   <th class="fbz-col-time" :aria-sort="sort==='time'?(order==='asc'?'ascending':'descending'):'none'"><button :disabled="busy" @click="sortBy('time')">修改时间<component v-if="sort==='time'" :is="order==='asc'?ArrowUp:ArrowDown"/></button></th>
   <th class="fbz-col-size" :aria-sort="sort==='size'?(order==='asc'?'ascending':'descending'):'none'"><button :disabled="busy" @click="sortBy('size')">大小<component v-if="sort==='size'" :is="order==='asc'?ArrowUp:ArrowDown"/></button></th>
   <th class="fbz-col-act"><span class="sr-only">操作</span></th>
  </tr></thead>
  <tbody>
   <tr v-for="e in entries" :key="e.path" class="file-row fbz-row">
    <td class="fbz-cell-name"><div class="fbz-name-wrap"><span class="fbz-tile" :class="e.isDir?'is-folder':'is-file'"><component :is="icon(e)"/></span>
     <div v-if="edit===e.path" class="fbz-name-main"><input ref="editInput" v-model="editName" :disabled="saving" class="fbz-input" aria-label="文件夹新名称" @keydown.enter.prevent="save(e)" @keydown.esc="!saving&&(edit='')"/></div>
     <div v-else class="fbz-name-main"><button v-if="e.isDir" :disabled="busy" class="fbz-name fbz-name-btn" :title="e.name" @click="navigate(e.path)"><template v-for="(p,i) in parts(e.name)" :key="i"><mark v-if="p.hit">{{p.text}}</mark><template v-else>{{p.text}}</template></template></button><div v-else class="fbz-name" :title="e.name"><template v-for="(p,i) in parts(e.name)" :key="i"><mark v-if="p.hit">{{p.text}}</mark><template v-else>{{p.text}}</template></template></div><p v-if="appliedSearch&&scope==='global'" class="fbz-sub" :title="e.path">{{e.path}}</p><p class="fbz-sub fbz-sub-mobile">{{modified(e.modified)}}<span v-if="!e.isDir"> · {{size(e.size)}}</span></p></div>
    </div></td>
    <td class="fbz-cell-time">{{modified(e.modified)}}</td>
    <td class="fbz-cell-size">{{e.isDir?'':size(e.size)}}</td>
    <td class="fbz-cell-act"><div class="fbz-actions"><template v-if="edit===e.path"><button class="fbz-icon-btn is-save" title="保存重命名" aria-label="保存重命名" :disabled="saving" @click="save(e)"><LoaderCircle v-if="saving" class="animate-spin"/><Check v-else/></button><button class="fbz-icon-btn" title="取消重命名" aria-label="取消重命名" :disabled="saving" @click="edit='' "><X/></button></template><template v-else><button v-if="e.isDir" class="fbz-icon-btn" :title="'重命名 '+e.name" :aria-label="'重命名 '+e.name" :disabled="busy||loading" @click="rename(e)"><Pencil/></button><button class="fbz-icon-btn is-del" :title="'删除 '+e.name" :aria-label="'删除 '+e.name" :disabled="busy||loading" @click="askDelete(e)"><Trash2/></button></template></div></td>
   </tr>
  </tbody></table></div>
  <div v-if="loading&&!entries.length" class="fbz-state" role="status"><LoaderCircle class="animate-spin spin"/>正在加载…</div>
  <div v-else-if="!entries.length&&!error" class="fbz-state"><FolderSearch/><p>{{search?'没有匹配的文件':'此文件夹为空'}}</p></div>
 </section>
 <div class="fbz-mobile-sort"><label for="mobile-sort">排序</label><select id="mobile-sort" v-model="sort" :disabled="busy" class="fbz-input"><option value="name">名称</option><option value="time">修改时间</option><option value="size">大小</option></select><button class="fbz-icon-btn" :disabled="busy" title="切换排序方向" aria-label="切换排序方向" @click="order=order==='asc'?'desc':'asc'"><component :is="order==='asc'?ArrowUp:ArrowDown"/></button></div>
 </template>
</main>
<dialog ref="dialog" class="fbz-dialog" aria-labelledby="delete-title" aria-describedby="delete-description" @cancel.prevent="closeDelete">
 <div class="fbz-dialog-head"><span class="fbz-dialog-ic"><TriangleAlert/></span><h2 id="delete-title">删除确认</h2></div>
 <p id="delete-description">确定要删除 <strong>{{target?.name}}</strong> 吗？此操作不可恢复。</p>
 <div class="fbz-dialog-foot"><button class="fbz-btn" :disabled="deleting" autofocus @click="closeDelete">取消</button><button class="fbz-btn is-danger" :disabled="deleting" @click="remove"><LoaderCircle v-if="deleting" class="animate-spin"/><Trash2 v-else/>{{deleting?'删除中…':'确认删除'}}</button></div>
</dialog>
<Transition name="fade"><div v-if="toast.text" role="status" aria-live="polite" class="fbz-toast" :class="toast.bad?'is-bad':'is-ok'"><TriangleAlert v-if="toast.bad"/><Check v-else/>{{toast.text}}</div></Transition>
</div>
</template>
