import {flushPromises, mount} from '@vue/test-utils'
import {afterEach, beforeEach, describe, expect, it, vi} from 'vitest'
import {ref} from 'vue'
import {bindConfigRevision} from '../api/configRevision'
import {getParameterPresets, saveParameterPreset} from '../api/parameters'
import RunParameterPresets from './RunParameterPresets.vue'
import RunParamsEditor from './RunParamsEditor.vue'
import TypedRunParams from './TypedRunParams.vue'

const {get, save, starting} = vi.hoisted(() => ({get: vi.fn(), save: vi.fn(), starting: { allowed: true }}))
vi.mock('../api/parameters', () => ({getParameterPresets: get, saveParameterPreset: save, deleteParameterPreset: vi.fn()}))
vi.mock('vue-i18n', () => ({useI18n: () => ({t: (key: string) => key})}))
vi.mock('../composables/usePermission', async () => {
  const {toValue} = await import('vue')
  return {
    usePermission: (query: Parameters<typeof toValue<{action: string}>>[0]) => ({
      allowed: ref(toValue(query).action === 'run.start' ? starting.allowed : true),
    }),
  }
})
vi.mock('../composables/useAuthorizedRequestScope', () => ({
  useIdentityRequestScope: () => ({active: () => true, run: (work: () => Promise<unknown>) => work(), requestOptions: {}}),
}))

const cleanup: Array<() => void> = []

const profile = {key: 'PROFILE', label: 'Profile', type: 'choice' as const, default: 'quick', required: true, options: ['quick', 'thorough']}

function render(values: Record<string, string>, manageOnly = false) {
  const wrapper = mount(RunParameterPresets, {
    props: {projectId: 'project-a', modelValue: values, manageOnly, definitions: [profile]},
    global: {
      stubs: {
        PermissionGate: {props: ['query'], template: '<slot />'},
        Select: {
          props: ['options'],
          emits: ['update:value'],
          template: '<div><button v-for="item in options" :key="item.value" :data-preset="item.value" @click="$emit(\'update:value\', item.value)">{{ item.label }}</button></div>',
        },
      },
    },
  })
  cleanup.push(() => wrapper.unmount())
  return wrapper
}

beforeEach(() => {
  starting.allowed = true
  vi.mocked(getParameterPresets).mockReset().mockImplementation(async () => bindConfigRevision({
    allowedKeys: ['PROFILE'],
    items: [
      {id: 'fast', name: 'Fast', values: {PROFILE: 'quick'}, needsReview: false},
      {id: 'stale', name: 'Old', values: null, needsReview: true},
    ],
  }, 'cfg-2'))
  vi.mocked(saveParameterPreset).mockReset().mockResolvedValue({id: 'saved'})
})

afterEach(() => cleanup.splice(0).forEach(unmount => unmount()))

describe('RunParameterPresets', () => {
  it('fills only preset fields and rejects stale values', async () => {
    const wrapper = render({OTHER: 'keep'})
    await flushPromises()
    await wrapper.get('[data-preset="stale"]').trigger('click')
    expect(wrapper.emitted('update:modelValue')).toBeUndefined()
    await wrapper.get('[data-preset="fast"]').trigger('click')
    expect(wrapper.emitted('update:modelValue')).toEqual([[{OTHER: 'keep', PROFILE: 'quick'}]])
  })

  it('saves opted-in values with the project revision, leaving the run form intact', async () => {
    const wrapper = render({PROFILE: 'quick', NOTES: 'do not save'})
    await flushPromises()
    await wrapper.findAll('button').find(button => button.text().endsWith('presetSaveAs'))!.trigger('click')
    await wrapper.get('input').setValue('Daily')
    await wrapper.findAll('button').find(button => button.text().endsWith('presetSave'))!.trigger('click')
    await flushPromises()
    expect(saveParameterPreset).toHaveBeenCalledWith('project-a', {
      id: '', name: 'Daily', values: {PROFILE: 'quick'},
    }, 'cfg-2', {})
    expect(wrapper.emitted('update:modelValue')).toBeUndefined()
  })

  it('allows a pipeline editor without run.start to see settings management', async () => {
    starting.allowed = false
    const manual = render({})
    await flushPromises()
    expect(manual.find('.parameter-presets').exists()).toBe(false)
    expect(getParameterPresets).not.toHaveBeenCalled()
    const management = render({}, true)
    await flushPromises()
    expect(getParameterPresets).toHaveBeenCalledOnce()
    expect(management.find('button[data-preset="fast"]').exists()).toBe(true)
    expect(management.findComponent(TypedRunParams).exists()).toBe(true)
  })

  it('refreshes the typed parameter controls when a preset fills the form', async () => {
    const wrapper = mount(TypedRunParams, {
      props: { defs: [profile], modelValue: {PROFILE: 'quick'} },
    })
    cleanup.push(() => wrapper.unmount())
    await wrapper.setProps({modelValue: {PROFILE: 'thorough'}})
    expect((wrapper.get('select').element as HTMLSelectElement).value).toBe('thorough')
    expect(wrapper.emitted('update:modelValue')).toBeUndefined()
  })

  it('refreshes the fallback editor for a runner who cannot load parameter definitions', async () => {
    const wrapper = mount(RunParamsEditor, {
      props: { modelValue: {PROFILE: 'quick'} },
    })
    cleanup.push(() => wrapper.unmount())
    await wrapper.setProps({modelValue: {PROFILE: 'thorough', CHECK: 'true'}})
    expect(wrapper.findAll('input.params-input--val').map(input => (input.element as HTMLInputElement).value))
      .toEqual(['thorough', 'true'])
    expect(wrapper.emitted('update:modelValue')).toBeUndefined()
  })
})
