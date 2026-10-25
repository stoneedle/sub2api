import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import PublicAnnouncements from '../PublicAnnouncements.vue'

const { listPublic } = vi.hoisted(() => ({ listPublic: vi.fn() }))
vi.mock('@/api/announcements', () => ({ default: { listPublic } }))
vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return { ...actual, useI18n: () => ({ t: (key: string) => key }) }
})

const notice = {
  id: 41,
  title: '公开 / Public',
  content: '**正文 / Content**\n\n<script>window.announcementLeak=true</script><a href="javascript:alert(1)">unsafe</a>\n\n' + '长'.repeat(300),
  created_at: '2099-01-01T00:00:00Z',
}

describe('PublicAnnouncements', () => {
  beforeEach(() => vi.resetAllMocks())

  it('reads the anonymous projection and uses the existing sanitized Markdown renderer', async () => {
    listPublic.mockResolvedValue([notice])
    const wrapper = mount(PublicAnnouncements)
    expect(wrapper.get('[role="status"]').text()).toBe('common.loading')
    await flushPromises()
    expect(listPublic).toHaveBeenCalledTimes(1)
    expect(wrapper.get('h3').text()).toBe(notice.title)
    expect(wrapper.get('strong').text()).toBe('正文 / Content')
    expect(wrapper.find('script').exists()).toBe(false)
    expect(wrapper.find('a[href^="javascript:"]').exists()).toBe(false)
    expect(wrapper.get('time').attributes('datetime')).toBe(notice.created_at)
    expect(wrapper.text()).toContain('长'.repeat(300))
    expect(wrapper.findAll('button')).toHaveLength(0) // no anonymous read receipt or popup lifecycle
  })

  it('shows the native empty state rather than inventing authenticated notices', async () => {
    listPublic.mockResolvedValue([])
    const wrapper = mount(PublicAnnouncements)
    await flushPromises()
    expect(wrapper.text()).toContain('announcements.empty')
    expect(wrapper.findAll('article')).toHaveLength(0)
  })

  it('makes a failed public read retryable without substituting private data', async () => {
    listPublic.mockRejectedValueOnce(new Error('offline')).mockResolvedValueOnce([notice])
    const wrapper = mount(PublicAnnouncements)
    await flushPromises()
    expect(wrapper.text()).toContain('announcements.loadFailed')
    await wrapper.get('button').trigger('click')
    await flushPromises()
    expect(listPublic).toHaveBeenCalledTimes(2)
    expect(wrapper.get('h3').text()).toBe(notice.title)
  })
})
