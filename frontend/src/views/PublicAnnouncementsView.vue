<template>
  <div class="min-h-screen bg-gray-50 px-4 py-6 dark:bg-dark-950 sm:px-6">
    <div class="mx-auto w-full min-w-0 max-w-3xl">
      <nav class="mb-8 flex flex-wrap items-center justify-between gap-3">
        <router-link to="/home" class="min-w-0 font-semibold text-gray-900 [overflow-wrap:anywhere] dark:text-white">{{ siteName }}</router-link>
        <LocaleSwitcher />
      </nav>
      <PublicAnnouncements />
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted } from 'vue'
import { useAppStore } from '@/stores'
import LocaleSwitcher from '@/components/common/LocaleSwitcher.vue'
import PublicAnnouncements from '@/components/common/PublicAnnouncements.vue'

const app = useAppStore()
const siteName = computed(() => app.siteName || 'Sub2API')
onMounted(() => {
  if (!app.publicSettingsLoaded) app.fetchPublicSettings()
})
</script>
