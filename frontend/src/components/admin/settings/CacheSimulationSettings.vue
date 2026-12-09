<template>
  <section aria-labelledby="cache-simulation-title" class="space-y-5">
    <div class="card space-y-3 p-6">
      <div class="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h2 id="cache-simulation-title" class="text-lg font-semibold">
            {{ t('admin.settings.cacheSimulation.heading') }}
          </h2>
          <p class="text-sm text-gray-500">{{ t('admin.settings.cacheSimulation.intro') }}</p>
        </div>
        <label class="flex cursor-pointer items-center gap-2"
          ><input
            v-model="form.enabled"
            type="checkbox"
            :disabled="!ready || busy"
          />{{ t('admin.settings.cacheSimulation.enable') }}</label
        >
      </div>
      <p
        class="rounded-lg bg-emerald-50 p-3 text-sm text-emerald-800 dark:bg-emerald-950 dark:text-emerald-200"
      >
        {{ t('admin.settings.cacheSimulation.isolation') }}
      </p>
    </div>
    <p v-if="!ready || notice" role="status" class="text-sm">
      {{ notice || t('admin.settings.cacheSimulation.loading') }}
      <button
        v-if="!ready && !busy"
        type="button"
        class="btn btn-secondary btn-sm"
        @click="load"
      >
        {{ t('admin.settings.cacheSimulation.retry') }}
      </button>
    </p>
    <div
      class="grid items-start gap-5 lg:grid-cols-[minmax(0,1.65fr)_minmax(16rem,1fr)]"
    >
      <fieldset class="min-w-0 space-y-4" :disabled="!ready || busy">
        <div class="card space-y-4 p-5">
          <h3 class="font-semibold">{{ t('admin.settings.cacheSimulation.distribution') }}</h3>
          <div
            v-for="r in ranges"
            :key="r.title"
            class="rounded-xl border border-gray-200 p-4 dark:border-dark-600"
          >
            <h4 class="font-medium">{{ t(`admin.settings.cacheSimulation.${r.title}`) }}</h4>
            <div class="mt-3 grid grid-cols-2 gap-3">
              <label v-for="(key, i) in r.keys" :key="key" class="text-sm"
                >{{ i === 0 ? t('admin.settings.cacheSimulation.min') : t('admin.settings.cacheSimulation.max') }} (%)<input
                  v-model.number="form[key]"
                  type="number"
                  min="0"
                  max="100"
                  step="1"
                  class="input mt-1"
              /></label>
            </div>
            <p class="mt-2 text-sm text-gray-500">{{ t(`admin.settings.cacheSimulation.${r.help}`) }}</p>
          </div>
          <label class="flex cursor-pointer items-center gap-2"
            ><input v-model="form.sync_miss" type="checkbox" />{{
              t('admin.settings.cacheSimulation.sync')
            }}</label
          >
        </div>
        <div class="card space-y-4 p-5">
          <h3 class="font-semibold">{{ t('admin.settings.cacheSimulation.independent') }}</h3>
          <p class="text-sm text-gray-500">{{ t('admin.settings.cacheSimulation.independentHelp') }}</p>
          <label class="flex cursor-pointer items-center gap-2"
            ><input v-model="form.scale_enabled" type="checkbox" />{{
              t('admin.settings.cacheSimulation.scale')
            }}</label
          ><label class="block text-sm"
            >{{ t('admin.settings.cacheSimulation.scalePercent') }} (%)<input
              v-model.number="form.scale_percent"
              type="number"
              min="1"
              max="1000"
              class="input mt-1"
          /></label>
          <label class="flex cursor-pointer items-center gap-2"
            ><input v-model="form.miss_enabled" type="checkbox" />{{
              t('admin.settings.cacheSimulation.miss')
            }}</label
          ><label class="block text-sm"
            >{{ t('admin.settings.cacheSimulation.probability') }} (%)<input
              v-model.number="form.miss_percent"
              type="number"
              min="0"
              max="100"
              class="input mt-1"
          /></label>
        </div>
        <div class="flex items-center justify-between gap-3">
          <span v-if="!valid" role="alert" class="text-sm text-red-600">{{
            t('admin.settings.cacheSimulation.invalid')
          }}</span
          ><button
            type="button"
            class="btn btn-primary ms-auto"
            :disabled="!valid || busy || !dirty"
            @click="save"
          >
            {{ t('admin.settings.cacheSimulation.save') }}
          </button>
        </div>
      </fieldset>
      <aside class="card space-y-4 p-5 lg:sticky lg:top-4">
        <div class="flex items-center justify-between">
          <h3 class="font-semibold">{{ t('admin.settings.cacheSimulation.preview') }}</h3>
          <button
            type="button"
            class="btn btn-secondary btn-sm"
            @click="resample"
          >
            {{ t('admin.settings.cacheSimulation.resample') }}
          </button>
        </div>
        <p class="text-sm text-gray-500">{{ t('admin.settings.cacheSimulation.fixture') }}</p>
        <div class="flex flex-wrap gap-1">
          <button
            v-for="s in scenarios"
            :key="s"
            type="button"
            :aria-pressed="mode === s"
            :class="[
              'btn btn-sm',
              mode === s ? 'btn-primary' : 'btn-secondary',
            ]"
            @click="mode = s"
          >
            {{ t(`admin.settings.cacheSimulation.${s}`) }}
          </button>
        </div>
        <template v-if="valid"
          ><div class="flex flex-wrap items-baseline justify-between gap-2">
            <div>
              <span class="text-xs text-gray-500">{{ t('admin.settings.cacheSimulation.readShare') }}</span>
              <p
                class="text-2xl font-semibold text-emerald-700 dark:text-emerald-400"
              >
                {{ Math.round((100 * preview.read) / preview.input) }}%
              </p>
            </div>
            <span
              class="rounded-full bg-amber-50 px-2 py-1 text-sm font-medium text-amber-800 dark:bg-amber-950 dark:text-amber-200"
              >×
              {{
                (form.scale_enabled ? form.scale_percent / 100 : 1).toFixed(2)
              }}</span
            >
          </div>
          <div
            class="flex h-3 overflow-hidden rounded-full bg-orange-400"
            aria-hidden="true"
          >
            <div
              class="bg-emerald-500"
              :style="{ width: (preview.read / preview.input) * 100 + '%' }"
            />
            <div
              class="bg-sky-500"
              :style="{ width: (preview.write / preview.input) * 100 + '%' }"
            />
          </div>
          <dl class="space-y-2 text-sm">
            <div
              v-for="k in counters"
              :key="k"
              class="flex justify-between gap-2 border-b border-gray-100 pb-2 dark:border-dark-600"
            >
              <dt>{{ t(`admin.settings.cacheSimulation.${k}`) }}</dt>
              <dd class="font-semibold tabular-nums">
                {{ preview[k].toLocaleString() }}
              </dd>
            </div>
          </dl></template
        >
        <p class="text-xs text-gray-500">{{ t('admin.settings.cacheSimulation.example') }}</p>
      </aside>
    </div>
  </section>
</template>
<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import {
  getCacheSimulation,
  saveCacheSimulation,
  type CacheSimulation,
} from '@/api/admin/cacheSimulation'
const { t } = useI18n()
const form = ref<CacheSimulation>({
  enabled: false,
  read_min: 90,
  read_max: 95,
  write_min: 90,
  write_max: 99,
  sync_miss: false,
  scale_enabled: false,
  scale_percent: 100,
  miss_enabled: false,
  miss_percent: 0,
})
const ranges = [
  { title: 'read', help: 'readHelp', keys: ['read_min', 'read_max'] },
  { title: 'write', help: 'writeHelp', keys: ['write_min', 'write_max'] },
] as const
const scenarios = ['stream', 'syncPreview', 'forced'] as const
const counters = ['read', 'write', 'uncached', 'input', 'output'] as const
const mode = ref<(typeof scenarios)[number]>('stream'),
  roll = ref([Math.random(), Math.random(), Math.random()])
const ready = ref(false),
  busy = ref(false),
  notice = ref(''),
  snapshot = ref('')
const dirty = computed(() => snapshot.value !== JSON.stringify(form.value))
const between = (v: number, min: number, max: number) =>
  Number.isInteger(v) && v >= min && v <= max
const valid = computed(() => {
  const f = form.value
  return (
    between(f.read_min, 0, 100) &&
    between(f.read_max, f.read_min, 100) &&
    between(f.write_min, 0, 100) &&
    between(f.write_max, f.write_min, 100) &&
    between(f.scale_percent, 1, 1000) &&
    between(f.miss_percent, 0, 100)
  )
})
function resample() {
  roll.value = [Math.random(), Math.random(), Math.random()]
}
const preview = computed(() => {
  const f = form.value
  const factor = f.scale_enabled ? f.scale_percent / 100 : 1,
    input = Math.round(10000 * factor),
    output = Math.round(1000 * factor)
  const forced =
    mode.value === 'forced' ||
    (mode.value === 'syncPreview' && f.enabled && f.sync_miss) ||
    (f.miss_enabled && (roll.value[2] ?? 0) * 100 < f.miss_percent)
  const pick = (a: number, b: number, r: number) =>
    a + Math.floor(r * (b - a + 1))
  const read =
    f.enabled && !forced
      ? Math.round(
          (input * pick(f.read_min, f.read_max, roll.value[0] ?? 0)) / 100,
        )
      : 0
  const write =
    f.enabled && !forced
      ? Math.round(
          ((input - read) *
            pick(f.write_min, f.write_max, roll.value[1] ?? 0)) /
            100,
        )
      : 0
  return { read, write, uncached: input - read - write, input, output }
})
async function load() {
  busy.value = true
  notice.value = ''
  try {
    form.value = await getCacheSimulation()
    snapshot.value = JSON.stringify(form.value)
    ready.value = true
  } catch {
    notice.value = t('admin.settings.cacheSimulation.loadError')
  } finally {
    busy.value = false
  }
}
async function save() {
  if (!ready.value || !valid.value || busy.value) return
  busy.value = true
  try {
    form.value = await saveCacheSimulation({ ...form.value })
    snapshot.value = JSON.stringify(form.value)
    notice.value = t('admin.settings.cacheSimulation.saved')
  } catch {
    notice.value = t('admin.settings.cacheSimulation.saveError')
  } finally {
    busy.value = false
  }
}
onMounted(load)
</script>
