import { describe, expect, it, vi } from 'vitest'
import { shallowMount } from '@vue/test-utils'
import AnnouncementTargetingEditor from '../AnnouncementTargetingEditor.vue'
import type { AnnouncementTargeting } from '@/types'

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return { ...actual, useI18n: () => ({ t: (key: string) => key }) }
})

describe('Announcement audience editing', () => {
  it('keeps legacy empty targeting signed-in-only until explicitly changed', async () => {
    const wrapper = shallowMount(AnnouncementTargetingEditor, { props: { modelValue: {}, groups: [] } })
    expect((wrapper.get('input[value="all"]').element as HTMLInputElement).checked).toBe(true)
    expect((wrapper.get('input[value="public"]').element as HTMLInputElement).checked).toBe(false)
    await wrapper.get('input[value="public"]').setValue()
    expect(wrapper.emitted('update:modelValue')?.at(-1)?.[0]).toEqual({ public: true, any_of: [] })
  })

  it('removes public visibility when switching to authenticated or targeted audiences', async () => {
    const wrapper = shallowMount(AnnouncementTargetingEditor, { props: { modelValue: { public: true }, groups: [] } })
    await wrapper.get('input[value="custom"]').setValue()
    const targeted = wrapper.emitted('update:modelValue')?.at(-1)?.[0] as AnnouncementTargeting
    expect(targeted.public).not.toBe(true)
    expect(targeted.any_of).toHaveLength(1)
    await wrapper.get('input[value="all"]').setValue()
    expect(wrapper.emitted('update:modelValue')?.at(-1)?.[0]).toEqual({ any_of: [] })
  })
})
