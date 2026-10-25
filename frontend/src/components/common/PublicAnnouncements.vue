<template>
  <section id="announcements" class="w-full min-w-0 scroll-mt-6" aria-labelledby="public-announcements-title">
    <h2 id="public-announcements-title" class="mb-4 text-lg font-semibold text-gray-900 dark:text-white">
      {{ t('announcements.title') }}
    </h2>
    <p v-if="loading" class="text-sm text-gray-500 dark:text-dark-400" role="status">{{ t('common.loading') }}</p>
    <div v-else-if="failed" class="flex flex-wrap items-center gap-3 text-sm text-gray-600 dark:text-dark-300" role="status">
      <span>{{ t('announcements.loadFailed') }}</span>
      <button type="button" class="btn btn-secondary" @click="load">{{ t('announcements.retry') }}</button>
    </div>
    <p v-else-if="items.length === 0" class="text-sm text-gray-500 dark:text-dark-400">{{ t('announcements.empty') }}</p>
    <div v-else class="space-y-4">
      <article v-for="item in renderedItems" :key="item.id" class="min-w-0 rounded-2xl border border-gray-200 bg-white p-5 dark:border-dark-700 dark:bg-dark-800">
        <h3 class="whitespace-pre-wrap text-base font-medium text-gray-900 [overflow-wrap:anywhere] dark:text-white">{{ item.title }}</h3>
        <time :datetime="item.created_at" class="mt-1 block text-xs text-gray-500 dark:text-dark-400">{{ formatDateTime(item.created_at) }}</time>
        <div class="announcement-markdown mt-4 min-w-0 max-w-full overflow-x-auto [overflow-wrap:anywhere]" v-html="item.html"></div>
      </article>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import announcementsAPI from '@/api/announcements'
import type { PublicAnnouncement } from '@/types'
import { renderAnnouncementMarkdown } from '@/utils/announcementMarkdown'
import { formatDateTime } from '@/utils/format'
import '@/styles/announcement-markdown.css'

const { t } = useI18n()
const items = ref<PublicAnnouncement[]>([])
const loading = ref(true)
const failed = ref(false)
const renderedItems = computed(() => items.value.map(item => ({ ...item, html: renderAnnouncementMarkdown(item.content) })))

async function load() {
  loading.value = true
  failed.value = false
  try {
    items.value = await announcementsAPI.listPublic()
  } catch {
    failed.value = true
  } finally {
    loading.value = false
  }
}

onMounted(load)
</script>
