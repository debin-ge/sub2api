import { mount } from '@vue/test-utils'
import { describe, expect, it, vi } from 'vitest'

import type { VideoPricingConfig } from '@/api/admin/modelPrices'
import VideoPricingEditor from '../VideoPricingEditor.vue'

vi.mock('vue-i18n', async (importOriginal) => ({
  ...(await importOriginal<typeof import('vue-i18n')>()),
  useI18n: () => ({ t: (key: string) => key }),
}))

function mountEditor(modelValue: VideoPricingConfig | null) {
  const wrapper = mount(VideoPricingEditor, {
    props: {
      modelValue,
      'onUpdate:modelValue': (value: VideoPricingConfig | null) => wrapper.setProps({ modelValue: value }),
    },
    global: { stubs: { Icon: true } },
  })
  return wrapper
}

const custom: VideoPricingConfig = {
  version: 1, enabled: true, currency: 'USD',
  rules: [{ key: 'flex', billing_unit: 'second', unit_price_usd: 0.05, conditions: { service_tiers: ['flex'] } }],
}

describe('VideoPricingEditor', () => {
  it('keeps half-filled rows while editing', async () => {
    const wrapper = mountEditor(null)
    await wrapper.find('[data-test="video-mode-enabled"]').trigger('click')
    await wrapper.find('[data-test="video-splitResolution"]').setValue(true)
    expect(wrapper.findAll('[data-test="video-price-row"]')).toHaveLength(2)

    await wrapper.find('[data-test="video-price-**"]').setValue('0.4')
    expect(wrapper.findAll('[data-test="video-price-row"]')).toHaveLength(2)
    expect(wrapper.props('modelValue')!.rules).toHaveLength(1)
    expect(wrapper.emitted('validation-change')!.at(-1)).toEqual([[]])
  })

  it('leaves custom rules untouched until the operator converts them', async () => {
    const wrapper = mountEditor(custom)
    expect(wrapper.find('[data-test="video-custom-rules"]').exists()).toBe(true)
    expect(wrapper.emitted('update:modelValue')).toBeUndefined()

    await wrapper.find('[data-test="video-convert-table"]').trigger('click')
    expect(wrapper.find('[data-test="video-price-table"]').exists()).toBe(true)
    expect(wrapper.emitted('validation-change')!.at(-1)).toEqual([['admin.modelPrices.video.error.empty']])
  })

  it('blocks saving while the JSON is broken and recovers once it is valid', async () => {
    const wrapper = mountEditor(custom)
    const textarea = wrapper.find('[data-test="video-json"] textarea')
    await textarea.setValue('{')
    expect(wrapper.emitted('validation-change')!.at(-1)).toEqual([['admin.modelPrices.video.error.json']])
    expect(wrapper.props('modelValue')).toEqual(custom)

    await textarea.setValue(JSON.stringify({ ...custom, rules: [{ key: 'a', billing_unit: 'second', unit_price_usd: 0.1 }] }))
    expect(wrapper.emitted('validation-change')!.at(-1)).toEqual([[]])
    expect(wrapper.find('[data-test="video-price-table"]').exists()).toBe(true)
  })
})
