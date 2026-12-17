<template>
  <div>
    <h3 class="mb-4"><i class="bi-arrow-left-right me-2"></i>Alist 同步</h3>
    <div class="alert alert-info py-2">
      按配置的目录对同步 Alist/OpenList 文件，支持任务队列、失败重试和状态追踪。
    </div>
    <ModuleConfigEditor type="alistsync" :defaults="defaults" @changed="load" />
    <div v-if="active.length" class="mb-3">
      <div class="d-flex flex-wrap gap-2 mb-2">
        <button v-for="cid in activeConfigs" :key="'stop-all-' + cid" class="btn btn-sm btn-outline-danger"
                @click="stopConfigAll(cid)">
          <i class="bi-stop-circle"></i> 停止 {{ cid }} 全部
        </button>
      </div>
      <div v-for="a in active" :key="a.config_id + a.file" class="card mb-2">
        <div class="card-body py-2">
          <div class="d-flex justify-content-between small mb-1">
            <span class="font-monospace text-truncate" style="max-width:50%">{{ a.file }}</span>
            <span class="d-flex align-items-center gap-2">
              <span class="text-muted">{{ a.config_id }} · {{ Math.floor(a.progress) }}% · {{ fmtSpeed(a.speed_bps) }}</span>
              <button class="btn btn-sm btn-outline-danger py-0 px-2" title="停止该文件的复制（不进失败重试队列）"
                      @click="stopCopy(a)">
                <i class="bi-stop-circle"></i> 停止
              </button>
            </span>
          </div>
          <div class="progress" style="height: 8px">
            <div class="progress-bar progress-bar-striped progress-bar-animated" :style="{ width: Math.min(100, Math.max(0, a.progress)) + '%' }"></div>
          </div>
        </div>
      </div>
    </div>
    <div class="table-responsive">
      <table class="table table-hover">
        <thead>
          <tr>
            <th>任务 ID</th>
            <th>配置 ID</th>
            <th>源路径</th>
            <th>目标路径</th>
            <th>状态</th>
            <th>尝试次数</th>
            <th>错误信息</th>
            <th>操作</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="t in tasks" :key="t.id">
            <td>{{ t.id }}</td>
            <td>{{ t.config_uid || t.sync_config_id || '-' }}</td>
            <td class="text-truncate" style="max-width:200px">{{ t.src_path }}</td>
            <td class="text-truncate" style="max-width:200px">{{ t.dst_path }}</td>
            <td>
              <span class="badge" :class="stateBadge(t.state)">{{ t.state }}</span>
            </td>
            <td>{{ t.attempts }}</td>
            <td class="text-truncate text-danger" style="max-width:200px">{{ t.last_error }}</td>
            <td>
              <button class="btn btn-sm btn-outline-primary me-1" @click="retry(t.id)"
                      :disabled="t.state === 'running' || t.state === 'succeeded' || t.state === 'canceled'"
                      :title="t.state === 'canceled' ? '已取消的任务随下轮同步自动恢复，无需重试' : ''">
                <i class="bi-arrow-repeat"></i> 重试
              </button>
              <button class="btn btn-sm btn-outline-warning me-1" @click="cancelTask(t)"
                      :disabled="t.state === 'succeeded' || t.state === 'canceled'"
                      :title="t.state === 'running' ? '停止跟踪并尽力取消服务端任务，标记 canceled' : '停止后续重试并标记 canceled'">
                <i class="bi-stop-circle"></i> {{ t.state === 'running' ? '停止' : '取消' }}
              </button>
              <button class="btn btn-sm btn-outline-danger" @click="removeTask(t)"
                      :disabled="t.state === 'running'">
                <i class="bi-trash"></i> 删除
              </button>
            </td>
          </tr>
        </tbody>
      </table>
    </div>
    <div v-if="!tasks.length" class="text-muted">暂无 Alist 同步任务</div>
    <ModuleCard v-for="m in syncModules" :key="m.id" :module="m"
      @run="triggerRun(m)" @toggle="toggleModule(m)" />
  </div>
</template>

<script setup>
import { ref, computed, onMounted, onUnmounted } from 'vue'
import ModuleCard from '../components/ModuleCard.vue'
import ModuleConfigEditor from '../components/ModuleConfigEditor.vue'
import { useRunningPoll } from '../useRunningPoll.js'

const tasks = ref([])
const syncModules = ref([])
const active = ref([])
let activeTimer = null
const { schedulePoll } = useRunningPoll(load, syncModules)
const defaults = { id: 'cloud-sync', enable: true, run_on_start: false, url: 'http://127.0.0.1:5244', username: '', password: '', token: '', pairs: [{ src: '/source', dst: '/target', delete_src: false, overwrite: 'if_newer' }], retry: { enabled: false, max_attempts: 10, backoff: 'expo', jitter: 0.2 }, qps_limit: 0, cron: '0 0 */2 * * *' }

function stateBadge(state) {
  return {
    pending: 'bg-secondary',
    running: 'bg-primary',
    succeeded: 'bg-success',
    failed: 'bg-warning text-dark',
    dead_letter: 'bg-danger',
    canceled: 'bg-dark'
  }[state] || 'bg-secondary'
}

async function load() {
  try {
    const [tRes, mRes] = await Promise.all([
      fetch('/api/sync/queue'),
      fetch('/api/modules')
    ])
    if (!tRes.ok) throw new Error((await tRes.json().catch(() => ({}))).error || '同步队列读取失败')
    if (!mRes.ok) throw new Error((await mRes.json().catch(() => ({}))).error || '模块读取失败')
    const queue = await tRes.json()
    const all = await mRes.json()
    tasks.value = Array.isArray(queue) ? queue : []
    syncModules.value = Array.isArray(all) ? all.filter(m => m.type === 'alistsync') : []
  } catch (e) {
    tasks.value = []
    syncModules.value = []
    console.error(e)
  }
  schedulePoll()
}

async function retry(tid) {
  await fetch(`/api/sync/queue/retry/${tid}`, { method: 'POST' })
  load()
}

async function removeTask(t) {
  if (!confirm(`确定删除同步任务“${t.dst_path}”吗？`)) return
  const res = await fetch(`/api/sync/queue/${t.id}`, { method: 'DELETE' })
  if (!res.ok) {
    const d = await res.json().catch(() => ({}))
    alert(d.error || '删除失败')
  }
  load()
}

// activeConfigs 当前在复制涉及的配置 ID（去重）：「停止该配置全部」入口
const activeConfigs = computed(() => [...new Set(active.value.map(a => a.config_id))])

async function stopCopy(a) {
  const res = await fetch('/api/sync/cancel', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ config_id: a.config_id, file: a.file })
  })
  if (!res.ok) {
    const d = await res.json().catch(() => ({}))
    alert(d.error || '停止失败')
  }
  loadActive()
}

async function stopConfigAll(cid) {
  if (!confirm(`确定停止配置“${cid}”的全部复制吗？排队中的文件将被跳过，已提交的将尽力取消服务端任务；均不进失败重试队列。`)) return
  const res = await fetch('/api/sync/cancel', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ config_id: cid })
  })
  if (!res.ok) {
    const d = await res.json().catch(() => ({}))
    alert(d.error || '停止失败')
  }
  loadActive()
}

// cancelTask 队列任务取消：停止后续重试并标记 canceled（running 行即「停止」）；
// 与「删除」不同，canceled 行保留在队列中可追溯、可删除
async function cancelTask(t) {
  const label = t.state === 'running' ? '停止' : '取消'
  if (!confirm(`确定${label}任务“${t.dst_path}”吗？${label}后不再重试，任务将标记为 canceled（可随时删除）。`)) return
  const res = await fetch(`/api/sync/queue/cancel/${t.id}`, { method: 'POST' })
  if (!res.ok) {
    const d = await res.json().catch(() => ({}))
    alert(d.error || `${label}失败`)
  }
  load()
}

function fmtSpeed(bps) {
  if (!bps || bps <= 0) return '-'
  const units = ['B/s', 'KB/s', 'MB/s', 'GB/s']
  let v = bps, i = 0
  while (v >= 1024 && i < units.length - 1) { v /= 1024; i++ }
  return `${v.toFixed(v >= 100 ? 0 : 1)} ${units[i]}`
}

async function loadActive() {
  try {
    const res = await fetch('/api/sync/active')
    if (res.ok) active.value = await res.json()
  } catch (e) { console.error(e) }
}

async function triggerRun(m) {
  await fetch(`/api/modules/${m.type}/${m.id}/run`, { method: 'POST' })
  await load()
  schedulePoll()
}

async function toggleModule(m) {
  await fetch(`/api/modules/${m.type}/${m.id}/toggle`, { method: 'POST' })
  load()
}

onMounted(() => {
  load()
  loadActive()
  activeTimer = setInterval(loadActive, 3000)
})
onUnmounted(() => { if (activeTimer) clearInterval(activeTimer) })
</script>
