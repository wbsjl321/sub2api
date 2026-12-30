<template>
  <section class="mb-6 rounded-xl border border-gray-200 p-5 dark:border-gray-700">
    <h3 class="font-semibold">聊天接口生图兼容</h3>
    <p class="mt-1 text-sm text-gray-500">只转换下方登记的专用模型。沿用生图权限、渠道与价格，不改变文本模型和原生接口。</p>
    <div v-if="config" class="mt-4 space-y-4">
      <div class="grid gap-3 sm:grid-cols-2">
        <label v-for="(label,k) in flags" :key="k" class="flex items-center gap-2 text-sm"><input v-model="config[k]" type="checkbox" />{{ label }}</label>
      </div>
      <label class="block text-sm">图片链接有效期（1–24 小时） <input v-model.number="config.hours" class="w-20 rounded border bg-transparent p-1" type="number" min="1" max="24" /></label>
      <label class="block text-sm">精确模型 ID → 通道（images 或 gemini）<textarea v-model="registry" rows="8" class="mt-2 w-full rounded border bg-transparent p-3 font-mono text-xs" spellcheck="false" /></label>
      <p v-if="config.pilot" class="text-sm text-amber-600">当前仅限指定验收密钥，正式开放请由部署管理员解除限制。</p>
      <UButton type="button" :loading="busy" @click="save">保存生图兼容设置</UButton>
    </div>
    <p role="status" class="mt-2 text-sm">{{ message }}</p>
  </section>
</template>
<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { apiClient } from '@/api/client'
const flags = {enabled:'启用协议转换',chat:'Chat Completions',responses:'Responses',stream:'SSE 流式返回',remote:'公网 HTTPS 参考图',inline:'Base64 参考图',multi:'多图输入（最多 4 张）'} as const
type Policy = Record<keyof typeof flags, boolean> & {hours:number; models:Record<string,string>; pilot:number}
const config = ref<Policy | null>(null)
const registry = ref('')
const busy = ref(false)
const message = ref('')
const url = '/admin/settings/image-bridge'
function apply(v:Policy){ config.value=v; registry.value=JSON.stringify(v.models,null,2) }
onMounted(async()=>{try{apply((await apiClient.get<Policy>(url)).data)}catch{message.value='暂时无法读取生图设置，请刷新后重试。'}})
async function save(){
 if (!config.value || busy.value) return
 busy.value=true
 try {const models=JSON.parse(registry.value);apply((await apiClient.put<Policy>(url,{...config.value,models})).data);message.value='已保存，下一次请求生效。'}
 catch{message.value='保存失败，请检查模型配置、有效期和管理员权限。'}finally{busy.value=false}
}
</script>
