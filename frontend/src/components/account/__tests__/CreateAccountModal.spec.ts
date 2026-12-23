import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { defineComponent } from 'vue'
import { flushPromises, mount } from '@vue/test-utils'
import {
  BUILTIN_PLATFORM_CATALOG,
  resetPlatformCatalog,
  setPlatformCatalog,
} from '@/constants/platformCatalog'

const {
  createAccountMock,
  checkMixedChannelRiskMock,
  probeUpstreamBillingMock,
  previewUpstreamGroup,
  syncUpstreamModelsMock,
  showErrorMock,
  showWarningMock,
  importCodexSessionMock,
  createOpenAICodexPATMock,
  authIsSimpleMode,
} = vi.hoisted(() => ({
  createAccountMock: vi.fn(),
  checkMixedChannelRiskMock: vi.fn(),
  probeUpstreamBillingMock: vi.fn(),
  previewUpstreamGroup: vi.fn(),
  syncUpstreamModelsMock: vi.fn(),
  showErrorMock: vi.fn(),
  showWarningMock: vi.fn(),
  importCodexSessionMock: vi.fn(),
  createOpenAICodexPATMock: vi.fn(),
  authIsSimpleMode: { value: true },
}))

vi.mock('@/stores/app', () => ({
	useAppStore: () => ({
		showError: showErrorMock,
		showSuccess: vi.fn(),
		showInfo: vi.fn(),
		showWarning: showWarningMock
	}),
}))

vi.mock('@/stores/auth', () => ({
  useAuthStore: () => ({
    get isSimpleMode() {
      return authIsSimpleMode.value
    },
  }),
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    accounts: {
		create: createAccountMock,
		checkMixedChannelRisk: checkMixedChannelRiskMock,
		probeUpstreamBilling: probeUpstreamBillingMock,
		previewUpstreamGroup,
		syncUpstreamModels: syncUpstreamModelsMock,
      importCodexSession: importCodexSessionMock,
      createOpenAICodexPAT: createOpenAICodexPATMock
    },
    antigravity: {
      refreshAntigravityToken: vi.fn().mockResolvedValue({ access_token: 'test-access-token' }),
    },
    settings: {
      getWebSearchEmulationConfig: vi.fn().mockResolvedValue({ enabled: false, providers: [] }),
      getSettings: vi.fn().mockResolvedValue({})
    },
    tlsFingerprintProfiles: {
      list: vi.fn().mockResolvedValue([])
    }
  }
}))

vi.mock('@/api/admin/accounts', () => ({
  getAntigravityDefaultModelMapping: vi.fn().mockResolvedValue({})
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string) => key
    })
  }
})

import CreateAccountModal from '../CreateAccountModal.vue'

const BaseDialogStub = defineComponent({
  name: 'BaseDialog',
  props: {
    show: {
      type: Boolean,
      default: false
    }
  },
  template: '<div v-if="show"><slot /><slot name="footer" /></div>'
})

const ModelWhitelistSelectorStub = defineComponent({
  name: 'ModelWhitelistSelector',
  props: {
    modelValue: {
      type: Array,
      default: () => []
    },
    platform: {
      type: String,
      default: ''
    },
    syncCredentials: {
      type: Object,
      default: undefined
    }
  },
	emits: ['update:modelValue', 'upstream-synced'],
  template: `
    <div data-testid="model-whitelist-selector">
      <span data-testid="model-whitelist-platform">{{ platform }}</span>
      <button
        type="button"
        data-testid="select-models"
        @click="$emit('update:modelValue', platform === 'zhipu' || platform === 'glm' ? ['GLM-4.7'] : platform === 'kimi' ? ['kimi-for-coding'] : platform === 'deepseek' ? ['deepseek-v4-pro'] : platform === 'windsurf' ? ['claude-sonnet-4.6'] : platform === 'opencode_go' ? ['opencode/gpt5-nano'] : platform === 'bytedance' ? ['doubao-seedance-1-0-pro-250528'] : platform === 'fal' ? ['fal-ai/veo3.1'] : platform === 'wavespeed' ? ['google/veo3.1/text-to-video'] : platform === 'runware' ? ['google:3@3'] : platform === 'flova' ? ['flova/seedance-2.5'] : ['gpt-5.2'])"
      >
        select
      </button>
      <span data-testid="model-whitelist-value">
        {{ Array.isArray(modelValue) ? modelValue.join(',') : '' }}
      </span>
    </div>
  `
})

const SelectStub = defineComponent({
  name: 'SelectStub',
  props: {
    modelValue: {
      type: [String, Number, Boolean, null],
      default: ''
    },
    options: {
      type: Array,
      default: () => []
    }
  },
  emits: ['update:modelValue'],
  template: `
    <select
      v-bind="$attrs"
      :value="modelValue"
      @change="$emit('update:modelValue', $event.target.value)"
    >
      <option v-for="option in options" :key="option.value" :value="option.value">
        {{ option.label }}
      </option>
    </select>
  `
})

const QuotaLimitCardStub = defineComponent({
  name: 'QuotaLimitCard',
  template: '<div data-testid="quota-limit-card" />'
})

const OAuthAuthorizationFlowStub = defineComponent({
  name: 'OAuthAuthorizationFlow',
  props: {
    showManualOption: Boolean,
    showCodexSessionImportOption: Boolean,
    showAgentIdentityOption: Boolean,
    showCodexPatOption: Boolean,
    initialInputMethod: String
  },
  data: () => ({ inputMethod: 'manual' }),
  emits: ['import-codex-session', 'import-codex-pat', 'validate-refresh-token'],
  template: `
    <div>
      <button data-testid="import-codex-session" @click="$emit('import-codex-session', 'session-json')">session</button>
      <button data-testid="import-codex-pat" @click="$emit('import-codex-pat', 'pat-token')">pat</button>
    </div>
  `
})

const GroupSelectorStub = defineComponent({
  name: 'GroupSelector',
  props: {
    modelValue: {
      type: Array,
      default: () => [],
    },
  },
  emits: ['update:modelValue'],
  template: `
    <button
      type="button"
      data-testid="select-pricing-groups"
      @click="$emit('update:modelValue', [1, 2])"
    >
      groups
    </button>
  `,
})

function mountModal(groups: any[] = []) {
  return mount(CreateAccountModal, {
    props: { show: true, proxies: [], groups },
    global: {
      stubs: {
        BaseDialog: BaseDialogStub,
        ConfirmDialog: true,
        Select: SelectStub,
        Icon: true,
        ProxySelector: true,
        ProxyAdBanner: true,
        GroupSelector: GroupSelectorStub,
        ModelWhitelistSelector: ModelWhitelistSelectorStub,
        QuotaLimitCard: QuotaLimitCardStub,
        OAuthAuthorizationFlow: OAuthAuthorizationFlowStub,
      },
    },
  })
}

async function selectButtonByText(wrapper: ReturnType<typeof mountModal>, text: string) {
  const button = wrapper.findAll('button').find(candidate => candidate.text().includes(text))
  expect(button).toBeDefined()
  await button?.trigger('click')
}

async function submitApiKeyAccount(
  platform: 'openai' | 'anthropic',
  enableLongContextBilling = false,
  disableUpstreamBillingProbe = false
) {
  const wrapper = mountModal()
  await selectButtonByText(
    wrapper,
    platform === 'openai' ? 'OpenAI' : 'admin.accounts.claudeConsole'
  )
  if (platform === 'openai') {
    await selectButtonByText(wrapper, 'API Key')
  }
  await wrapper
    .get('form#create-account-form input[type="text"]')
    .setValue(`${platform} account`)
  await wrapper
    .get('form#create-account-form input[type="password"]')
    .setValue('test-api-key')
  if (enableLongContextBilling) {
    await wrapper.get('[data-testid="openai-long-context-billing-toggle"]').trigger('click')
  }
  if (disableUpstreamBillingProbe) {
    await wrapper.get('[data-testid="upstream-billing-auto-probe"]').trigger('click')
  }
  await wrapper.get('form#create-account-form').trigger('submit.prevent')
  await flushPromises()
  return wrapper
}

async function openCodexImportStep(toggleClicks = 0) {
  const wrapper = mountModal()
  await selectButtonByText(wrapper, 'OpenAI')
  for (let click = 0; click < toggleClicks; click += 1) {
    await wrapper.get('[data-testid="openai-long-context-billing-toggle"]').trigger('click')
  }
  await wrapper.get('form#create-account-form input[type="text"]').setValue('Codex import')
  await wrapper.get('form#create-account-form').trigger('submit.prevent')
  return wrapper
}

describe('CreateAccountModal', () => {
  beforeEach(() => {
    authIsSimpleMode.value = true
    createAccountMock.mockReset().mockResolvedValue({ id: 42, platform: 'openai', type: 'apikey' })
    checkMixedChannelRiskMock.mockReset().mockResolvedValue({ has_risk: false })
    probeUpstreamBillingMock.mockReset().mockResolvedValue({})
    syncUpstreamModelsMock.mockReset().mockResolvedValue({ models: [], metadata: {} })
    showErrorMock.mockReset()
    showWarningMock.mockReset()
    importCodexSessionMock.mockReset().mockResolvedValue({
      created: 1,
      updated: 0,
      skipped: 0,
      failed: 0,
      errors: [],
      warnings: []
    })
    createOpenAICodexPATMock.mockReset().mockResolvedValue({})
  })

  afterEach(() => vi.useRealTimers())

  it('creates ByteDance as an API-key account with an optional base URL and Seedance whitelist', async () => {
    const wrapper = mountModal()

    await wrapper.get('[data-testid="create-platform-bytedance"]').trigger('click')
    await wrapper.get('[data-tour="account-form-name"]').setValue('Seedance account')
    expect((wrapper.get('[data-testid="api-key-base-url"]').element as HTMLInputElement).value).toBe('')
    await wrapper.get('[data-testid="api-key-value"]').setValue('ark-secret')

    const selector = wrapper.findComponent(ModelWhitelistSelectorStub)
    expect(selector.props('platform')).toBe('bytedance')
    expect(selector.props('syncCredentials')).toEqual(expect.objectContaining({
      platform: 'bytedance',
      type: 'apikey',
      base_url: undefined,
      api_key: 'ark-secret'
    }))
    expect(Object.keys(selector.props('syncCredentials')?.model_mapping ?? {})).toEqual(
      expect.arrayContaining([
        'doubao-seedance-1-0-pro-250528',
        'doubao-seedance-1-0-lite-t2v-250428'
      ])
    )
    await wrapper.get('[data-testid="select-models"]').trigger('click')
    expect(wrapper.find('[data-testid="openai-internal-relay-toggle"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="upstream-billing-auto-probe"]').exists()).toBe(false)

    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    const payload = createAccountMock.mock.calls[0]?.[0]
    expect(payload).toEqual(expect.objectContaining({
      name: 'Seedance account',
      platform: 'bytedance',
      type: 'apikey',
      upstream_billing_probe_enabled: false,
      credentials: expect.objectContaining({
        api_key: 'ark-secret',
        base_url: '',
        model_mapping: {
          'doubao-seedance-1-0-pro-250528': 'doubao-seedance-1-0-pro-250528'
        }
      })
    }))
    expect(payload.extra?.internal_relay).toBeUndefined()
    // native 是后端缺省值，不写进凭据，保持凭据最小化。
    expect(payload.credentials?.protocol_mode).toBeUndefined()
    expect(probeUpstreamBillingMock).not.toHaveBeenCalled()
  })

  it('ByteDance 选择 OpenAI 兼容转发时写入 protocol_mode 并保留中转站地址', async () => {
    const wrapper = mountModal()

    await wrapper.get('[data-testid="create-platform-bytedance"]').trigger('click')
    await wrapper.get('[data-tour="account-form-name"]').setValue('Seedance relay')
    await wrapper.get('[data-testid="bytedance-protocol-mode"]').setValue('openai_compatible')
    await wrapper.get('[data-testid="api-key-base-url"]').setValue('https://relay.example.com/v1')
    await wrapper.get('[data-testid="api-key-value"]').setValue('relay-secret')
    await wrapper.get('[data-testid="select-models"]').trigger('click')

    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.credentials).toEqual(expect.objectContaining({
      api_key: 'relay-secret',
      base_url: 'https://relay.example.com/v1',
      protocol_mode: 'openai_compatible'
    }))
  })

  // 后端对缺 base_url 的 openai_compatible 账号直接判不可调度，放行只会得到一个
  // 永远轮不到的账号，所以必须在提交前拦住。
  it('ByteDance OpenAI 兼容转发缺少 Base URL 时拒绝提交', async () => {
    const wrapper = mountModal()

    await wrapper.get('[data-testid="create-platform-bytedance"]').trigger('click')
    await wrapper.get('[data-tour="account-form-name"]').setValue('Seedance relay')
    await wrapper.get('[data-testid="bytedance-protocol-mode"]').setValue('openai_compatible')
    await wrapper.get('[data-testid="api-key-value"]').setValue('relay-secret')
    await wrapper.get('[data-testid="select-models"]').trigger('click')

    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).not.toHaveBeenCalled()
    expect(showErrorMock).toHaveBeenCalledWith('admin.accounts.bytedance.protocolMode.baseUrlRequired')
  })

  // 三家聚合视频供应商与 ByteDance 同一套约束：强制 apikey、base_url 可空、
  // 没有 protocol_mode 下拉，也不暴露 OpenAI 内部转发与上游倍率探测开关。
  describe.each([
    { platform: 'fal', label: 'fal.ai', model: 'fal-ai/veo3.1' },
    { platform: 'wavespeed', label: 'WaveSpeed', model: 'google/veo3.1/text-to-video' },
    { platform: 'runware', label: 'Runware', model: 'google:3@3' },
    { platform: 'flova', label: 'Flova', model: 'flova/seedance-2.5' }
  ])('video vendor $platform', ({ platform, label, model }) => {
    it(`creates ${label} as an API-key account with an optional base URL and no protocol mode`, async () => {
      const wrapper = mountModal()

      await wrapper.get(`[data-testid="create-platform-${platform}"]`).trigger('click')
      await wrapper.get('[data-tour="account-form-name"]').setValue(`${label} account`)
      expect((wrapper.get('[data-testid="api-key-base-url"]').element as HTMLInputElement).value).toBe('')
      await wrapper.get('[data-testid="api-key-value"]').setValue('vendor-secret')

      expect(wrapper.find('[data-testid="bytedance-protocol-mode"]').exists()).toBe(false)
      expect(wrapper.find('[data-testid="openai-internal-relay-toggle"]').exists()).toBe(false)
      expect(wrapper.find('[data-testid="upstream-billing-auto-probe"]').exists()).toBe(false)

      const selector = wrapper.findComponent(ModelWhitelistSelectorStub)
      expect(selector.props('platform')).toBe(platform)
      expect(selector.props('syncCredentials')).toEqual(expect.objectContaining({
        platform,
        type: 'apikey',
        base_url: undefined,
        api_key: 'vendor-secret'
      }))
      await wrapper.get('[data-testid="select-models"]').trigger('click')

      await wrapper.get('form#create-account-form').trigger('submit.prevent')
      await flushPromises()

      expect(createAccountMock).toHaveBeenCalledTimes(1)
      const payload = createAccountMock.mock.calls[0]?.[0]
      expect(payload).toEqual(expect.objectContaining({
        name: `${label} account`,
        platform,
        type: 'apikey',
        upstream_billing_probe_enabled: false,
        credentials: expect.objectContaining({
          api_key: 'vendor-secret',
          base_url: '',
          model_mapping: { [model]: model }
        })
      }))
      expect(payload.extra?.internal_relay).toBeUndefined()
      expect(payload.credentials?.protocol_mode).toBeUndefined()
      expect(probeUpstreamBillingMock).not.toHaveBeenCalled()
    })
  })

  // Flova 在通用视频供应商约束之上多一组运行参数：默认值随凭据一并提交，
  // 非法值（容忍度越界）在提交前拦住。
  describe('flova runtime settings', () => {
    it('only renders the flova fields block for flova and submits spec 9.1 defaults', async () => {
      createAccountMock.mockReset().mockResolvedValue({ id: 1 })
      const wrapper = mountModal()

      await wrapper.get('[data-testid="create-platform-runware"]').trigger('click')
      expect(wrapper.find('[data-testid="flova-fields"]').exists()).toBe(false)

      await wrapper.get('[data-testid="create-platform-flova"]').trigger('click')
      expect(wrapper.find('[data-testid="flova-fields"]').exists()).toBe(true)
      expect((wrapper.get('[data-testid="flova-max-run-minutes"]').element as HTMLInputElement).value).toBe('60')
      expect((wrapper.get('[data-testid="flova-price-drift-tolerance"]').element as HTMLInputElement).value).toBe('0.1')
      expect((wrapper.get('[data-testid="flova-min-credits-reserve"]').element as HTMLInputElement).value).toBe('60')
      expect(wrapper.get('[data-testid="flova-auto-confirm-high-cost"]').attributes('aria-checked')).toBe('true')
      expect(wrapper.get('[data-testid="flova-auto-confirm-high-cost"]').attributes('disabled')).toBeDefined()
      expect(wrapper.get('[data-testid="flova-auto-confirm-credits-max"]').attributes('disabled')).toBeDefined()

      await wrapper.get('[data-tour="account-form-name"]').setValue('Flova account')
      await wrapper.get('[data-testid="api-key-value"]').setValue('flova-secret')
      await wrapper.get('[data-testid="flova-upload-url"]').setValue('https://upload.example.com/v2/upload')
      await wrapper.get('[data-testid="flova-skill-id"]').setValue('skill_123')
      await wrapper.get('[data-testid="flova-min-credits-reserve"]').setValue('120')
      await wrapper.get('[data-testid="select-models"]').trigger('click')

      await wrapper.get('form#create-account-form').trigger('submit.prevent')
      await flushPromises()

      expect(createAccountMock).toHaveBeenCalledTimes(1)
      const payload = createAccountMock.mock.calls[0]?.[0]
      expect(payload.platform).toBe('flova')
      expect(payload.type).toBe('apikey')
      expect(payload.credentials).toEqual(expect.objectContaining({
        api_key: 'flova-secret',
        base_url: '',
        upload_url: 'https://upload.example.com/v2/upload',
        env_name: '',
        skill_id: 'skill_123',
        max_run_minutes: 60,
        auto_confirm_high_cost: true,
        price_drift_tolerance: 0.1,
        auto_confirm_credits_max: 0,
        round_fee_credits: 0,
        min_credits_reserve: 120,
        model_mapping: { 'flova/seedance-2.5': 'flova/seedance-2.5' }
      }))
      expect(payload.credentials.client_version).toBeUndefined()
    })

    it('rejects an out-of-range price drift tolerance before calling the API', async () => {
      createAccountMock.mockReset().mockResolvedValue({ id: 1 })
      const wrapper = mountModal()

      await wrapper.get('[data-testid="create-platform-flova"]').trigger('click')
      await wrapper.get('[data-tour="account-form-name"]').setValue('Flova account')
      await wrapper.get('[data-testid="api-key-value"]').setValue('flova-secret')
      await wrapper.get('[data-testid="flova-price-drift-tolerance"]').setValue('1.5')

      await wrapper.get('form#create-account-form').trigger('submit.prevent')
      await flushPromises()

      expect(createAccountMock).not.toHaveBeenCalled()
    })
  })

  it('submits MiniMax Token Plan API key credentials with both upstream base URLs', async () => {
    createAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    createAccountMock.mockResolvedValue({ id: 1 })

    const wrapper = mountModal()

    await wrapper.get('[data-tour="account-form-name"]').setValue('MiniMax Token Plan')
    await wrapper.get('[data-testid="create-platform-minimax"]').trigger('click')
    await wrapper.get('[data-testid="minimax-api-key"]').setValue('sk-cp-test')
    expect(wrapper.findComponent(ModelWhitelistSelectorStub).props('syncCredentials')).toEqual({
      platform: 'minimax',
      type: 'apikey',
      base_url: 'https://api.minimaxi.com/v1',
      api_key: 'sk-cp-test'
    })
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    const payload = createAccountMock.mock.calls[0]?.[0]
    expect(payload).toEqual(expect.objectContaining({
      name: 'MiniMax Token Plan',
      platform: 'minimax',
      type: 'apikey',
      credentials: expect.objectContaining({
        api_key: 'sk-cp-test',
        auth_scheme: 'bearer',
        account_mode: 'payg',
        api_protocol: 'adaptive',
        base_url: 'https://api.minimaxi.com/v1',
        base_url_anthropic: 'https://api.minimaxi.com/anthropic',
        base_url_openai: 'https://api.minimaxi.com/v1',
        api_base_urls: {
          chat_completions: 'https://api.minimaxi.com/v1',
          anthropic: 'https://api.minimaxi.com/anthropic',
          responses: 'https://api.minimaxi.com/v1'
        }
      })
    }))
    expect(payload.credentials.model_mapping).toBeUndefined()
    expect(checkMixedChannelRiskMock).not.toHaveBeenCalled()
  })

  it('fills the name and notes from the unsaved API key and its adaptive Chat URL', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'Kimi')
    await wrapper.get('[data-testid="cn-adaptive-base-url-chat_completions"]').setValue('https://relay.example/v1')
    await wrapper.get('form input[type="password"]').setValue('test-key')
    previewUpstreamGroup.mockResolvedValue({ name: '标准组', notes: '共享账号' })

    await selectButtonByText(wrapper, 'admin.accounts.upstreamBilling.syncGroup')
    await flushPromises()

    expect(previewUpstreamGroup).toHaveBeenCalledWith({
      platform: 'kimi', base_url: 'https://relay.example/v1', api_key: 'test-key', proxy_id: null
    }, expect.anything())
    expect(wrapper.get<HTMLInputElement>('[data-tour="account-form-name"]').element.value).toBe('标准组')
    expect(wrapper.get<HTMLTextAreaElement>('textarea').element.value).toBe('共享账号')
    expect(createAccountMock).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('creates an API key account with group sync only after opt-in', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    await wrapper.get('[data-tour="account-form-name"]').setValue('local')
    await wrapper.get('form input[type="password"]').setValue('synthetic-key')
    const group = wrapper.get('[data-testid="upstream-billing-group-sync"]')
    const probe = wrapper.get('[data-testid="upstream-billing-auto-probe"]')
    expect(group.attributes('aria-checked')).toBe('false')
    await probe.trigger('click')
    await group.trigger('click')
    expect(probe.attributes('aria-checked')).toBe('true')
    await wrapper.get('#create-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(createAccountMock.mock.calls[0]?.[0]).toMatchObject({
      upstream_billing_group_sync_enabled: true, upstream_billing_probe_enabled: true
    })
    wrapper.unmount()
  })

  it('can create a passthrough account with model filtering enabled', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('filtered passthrough')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('synthetic-key')
    await wrapper.get('[data-testid="create-openai-passthrough-toggle"]').trigger('click')
    await wrapper.get('[data-testid="create-openai-passthrough-model-filter"]').setValue(true)
    wrapper.getComponent(ModelWhitelistSelectorStub).vm.$emit('update:modelValue', ['qwen3.8-max'])
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    const payload = createAccountMock.mock.calls[0]?.[0]
    expect(payload.extra.openai_passthrough).toBe(true)
    expect(payload.extra.openai_passthrough_model_filter).toBe(true)
    expect(payload.credentials.model_mapping).toEqual({ 'qwen3.8-max': 'qwen3.8-max' })
    wrapper.unmount()
  })

  it('sets month and year expiry presets without submitting the account form', async () => {
    vi.useFakeTimers({ toFake: ['Date'] })
    vi.setSystemTime(new Date('2026-01-31T12:34:00'))
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('expiry account')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('test-api-key')
    const input = wrapper.get<HTMLInputElement>('input[type="datetime-local"]')

    for (const [label, expected] of [
      ['payment.oneMonth', '2026-02-28T12:34'],
      ['payment.oneYear', '2027-01-31T12:34'],
    ]) {
      const button = wrapper.findAll('button').find((candidate) => candidate.text() === label)!
      expect(button.attributes('type')).toBe('button')
      await button.trigger('click')
      expect(input.element.value).toBe(expected)
      expect(createAccountMock).not.toHaveBeenCalled()
    }

    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(createAccountMock.mock.calls[0]?.[0]?.expires_at).toBe(new Date('2027-01-31T12:34:00').getTime() / 1000)
    wrapper.unmount()
  })

  it('allows a manually entered expiry to override a preset before account creation', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('custom expiry account')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('test-api-key')
    await selectButtonByText(wrapper, 'payment.oneMonth')
    await wrapper.get('input[type="datetime-local"]').setValue('2030-04-15T09:20')

    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(createAccountMock.mock.calls[0]?.[0]?.expires_at).toBe(new Date('2030-04-15T09:20:00').getTime() / 1000)
    wrapper.unmount()
  })

  it('hides only the redundant account toggle when every selected group enables tier pricing', async () => {
    authIsSimpleMode.value = false
    const wrapper = mountModal([
      { id: 1, long_context_pricing_enabled: true },
      { id: 2, long_context_pricing_enabled: true },
    ])

    await selectButtonByText(wrapper, 'OpenAI')
    await wrapper.get('[data-testid="select-pricing-groups"]').trigger('click')

    expect(wrapper.find('[data-testid="openai-long-context-billing-toggle"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="create-openai-ws-mode"]').exists()).toBe(true)
  })

  it('keeps the account toggle when any selected group disables tier pricing', async () => {
    authIsSimpleMode.value = false
    const wrapper = mountModal([
      { id: 1, long_context_pricing_enabled: true },
      { id: 2, long_context_pricing_enabled: false },
    ])

    await selectButtonByText(wrapper, 'OpenAI')
    await wrapper.get('[data-testid="select-pricing-groups"]').trigger('click')

    expect(wrapper.find('[data-testid="openai-long-context-billing-toggle"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="create-openai-ws-mode"]').exists()).toBe(true)
  })

  it('sends false explicitly for normal OpenAI account creation by default', async () => {
    await submitApiKeyAccount('openai')

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.extra?.openai_long_context_billing_enabled).toBe(false)
  })

  it('omits the upstream request id header from extra when left empty', async () => {
    await submitApiKeyAccount('openai')

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.extra).not.toHaveProperty('upstream_request_id_header')
  })

  it('sends the trimmed upstream request id header in extra when filled', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('openai account')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('test-api-key')
    await wrapper.get('[data-testid="upstream-request-id-header"]').setValue('  X-Oneapi-Request-Id  ')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.extra?.upstream_request_id_header).toBe('X-Oneapi-Request-Id')
  })

  it('omits images_url_to_b64_json from extra by default', async () => {
    await submitApiKeyAccount('openai')

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.extra).not.toHaveProperty('images_url_to_b64_json')
  })

  it('sends images_url_to_b64_json in extra when the toggle is enabled', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('openai account')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('test-api-key')
    await wrapper.get('[data-testid="openai-images-url-to-b64-json-toggle"]').trigger('click')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.extra?.images_url_to_b64_json).toBe(true)
  })

  it('omits image size tiers by default and sends restricted tiers when set', async () => {
    await submitApiKeyAccount('openai')
    expect(createAccountMock.mock.calls[0]?.[0]?.extra).not.toHaveProperty('openai_image_size_tiers')

    createAccountMock.mockClear()
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('openai account')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('test-api-key')
    await wrapper.get('[data-testid="openai-image-size-tier-1K"]').setValue(false)
    await wrapper.get('[data-testid="openai-image-size-tier-2K"]').setValue(false)
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.extra?.openai_image_size_tiers).toEqual(['4K'])
  })

  it('persists upstream model metadata after creating an account from preview', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('OpenCode account')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('test-api-key')
    await wrapper.get('[data-testid="model-whitelist-selector"]').trigger('click')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledOnce()
    expect(syncUpstreamModelsMock).toHaveBeenCalledWith(42)
  })

  it('includes the current concrete model mapping in preview credentials', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('test-api-key')
    await wrapper.get('[data-testid="model-whitelist-selector"]').trigger('click')
    await flushPromises()

    expect(wrapper.getComponent(ModelWhitelistSelectorStub).props('syncCredentials')).toMatchObject({
      model_mapping: { 'gpt-5.2': 'gpt-5.2' }
    })
  })

  it('runs formal capability sync after creating an account with explicit mappings', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('Mapped account')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('test-api-key')
    await selectButtonByText(wrapper, 'admin.accounts.modelMapping')
    await selectButtonByText(wrapper, 'admin.accounts.addMapping')
    await wrapper.get('input[placeholder="admin.accounts.requestModel"]').setValue('public-glm')
    await wrapper.get('input[placeholder="admin.accounts.actualModel"]').setValue('glm-5.3')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock.mock.calls[0]?.[0]?.credentials?.model_mapping).toEqual({
      'public-glm': 'glm-5.3'
    })
    expect(syncUpstreamModelsMock).toHaveBeenCalledWith(42)
  })

  it('warns when post-create capability metadata remains incomplete', async () => {
    syncUpstreamModelsMock.mockResolvedValue({
      models: ['x-preview-f-free'],
      warnings: [{ code: 'upstream_model_metadata_incomplete', message: 'metadata incomplete' }],
    })
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('OpenCode account')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('test-api-key')
    await wrapper.get('[data-testid="model-whitelist-selector"]').trigger('click')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(showWarningMock).toHaveBeenCalledWith(
      'admin.accounts.syncUpstreamModelsMetadataIncomplete'
    )
  })

  // namespace 摊平是仅 OAuth 的兼容开关：API Key 走 chat completions 回退桥时由桥自行摊平
  it('shows the Codex namespace flatten toggle only for OpenAI OAuth accounts', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')

    expect(wrapper.find('[data-testid="create-openai-flatten-namespaces-toggle"]').exists()).toBe(
      true
    )

    await selectButtonByText(wrapper, 'API Key')
    expect(wrapper.find('[data-testid="create-openai-flatten-namespaces-toggle"]').exists()).toBe(
      false
    )
  })

  it('shows the Codex request compression toggle only for OpenAI OAuth accounts', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')

    expect(wrapper.find('[data-testid="create-codex-request-compression-toggle"]').exists()).toBe(
      true
    )

    await selectButtonByText(wrapper, 'API Key')
    expect(wrapper.find('[data-testid="create-codex-request-compression-toggle"]').exists()).toBe(
      false
    )
  })

  it('sends Codex request compression only after the toggle is enabled', async () => {
    const untouched = await openCodexImportStep()
    await untouched.get('[data-testid="import-codex-session"]').trigger('click')
    await flushPromises()
    expect(importCodexSessionMock.mock.calls[0]?.[0]?.extra).not.toHaveProperty(
      'codex_request_compression'
    )

    importCodexSessionMock.mockClear()
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await wrapper.get('[data-testid="create-codex-request-compression-toggle"]').trigger('click')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('Codex import')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await wrapper.get('[data-testid="import-codex-session"]').trigger('click')
    await flushPromises()

    expect(importCodexSessionMock.mock.calls[0]?.[0]?.extra?.codex_request_compression).toBe(true)
  })

  it('shows and submits Codex video_read bridge override for OpenAI OAuth and explicit opt-in for OpenAI API Key accounts', async () => {
    const untouched = await openCodexImportStep()
    await untouched.get('[data-testid="import-codex-session"]').trigger('click')
    await flushPromises()
    expect(importCodexSessionMock.mock.calls[0]?.[0]?.extra).not.toHaveProperty('codex_video_read_bridge')
    untouched.unmount()

    importCodexSessionMock.mockClear()
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    expect(wrapper.find('[data-testid="create-codex-video-read-bridge-select"]').exists()).toBe(true)

    await wrapper.findComponent('[data-testid="create-codex-video-read-bridge-select"]').vm.$emit('update:modelValue', 'enabled')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('Codex Video OAuth')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await wrapper.get('[data-testid="import-codex-session"]').trigger('click')
    await flushPromises()
    expect(importCodexSessionMock.mock.calls[0]?.[0]?.extra?.codex_video_read_bridge).toBe(true)
    wrapper.unmount()

    // OpenAI API Key defaults to disabled (omits codex_video_read_bridge) and supports explicit opt-in.
    createAccountMock.mockClear()
    const apiKeyDefaultWrapper = await submitApiKeyAccount('openai')
    expect(createAccountMock.mock.calls[0]?.[0]?.extra).not.toHaveProperty('codex_video_read_bridge')
    apiKeyDefaultWrapper.unmount()

    createAccountMock.mockClear()
    const apiKeyWrapper = mountModal()
    await selectButtonByText(apiKeyWrapper, 'OpenAI')
    await selectButtonByText(apiKeyWrapper, 'API Key')
    const apiKeySelect = apiKeyWrapper.findComponent('[data-testid="create-codex-video-read-bridge-select"]')
    expect(apiKeySelect.exists()).toBe(true)
    expect((apiKeySelect.props('options') as Array<{ value: string }>).map(o => o.value)).toEqual(['disabled', 'enabled'])
    await apiKeySelect.vm.$emit('update:modelValue', 'enabled')
    await apiKeyWrapper.get('form#create-account-form input[type="text"]').setValue('Codex Video Relay APIKey')
    await apiKeyWrapper.get('form#create-account-form input[type="password"]').setValue('sk-relay-video')
    await apiKeyWrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()
    expect(createAccountMock.mock.calls[0]?.[0]?.extra?.codex_video_read_bridge).toBe(true)
    apiKeyWrapper.unmount()

    // Non-OpenAI API Key does not show the control.
    const anthropicWrapper = mountModal()
    await selectButtonByText(anthropicWrapper, 'admin.accounts.claudeConsole')
    expect(anthropicWrapper.find('[data-testid="create-codex-video-read-bridge-select"]').exists()).toBe(false)
    anthropicWrapper.unmount()
  })

  it('enables upstream billing probes by default for new OpenAI API key accounts', async () => {
    await submitApiKeyAccount('openai')

    expect(createAccountMock.mock.calls[0]?.[0]?.upstream_billing_probe_enabled).toBe(true)
  })

  it('waits for the initial upstream billing probe before refreshing the account list', async () => {
    let resolveProbe: (() => void) | undefined
    probeUpstreamBillingMock.mockImplementationOnce(
      () => new Promise<void>((resolve) => {
        resolveProbe = resolve
      })
    )

    const wrapper = await submitApiKeyAccount('openai')

    expect(probeUpstreamBillingMock).toHaveBeenCalledWith(42)
    expect(wrapper.emitted('created')).toBeUndefined()

    resolveProbe?.()
    await flushPromises()

    expect(wrapper.emitted('created')).toHaveLength(1)
  })

  it('sends an explicit disabled state when the create toggle is turned off', async () => {
    await submitApiKeyAccount('openai', false, true)

    expect(createAccountMock.mock.calls[0]?.[0]?.upstream_billing_probe_enabled).toBe(false)
    expect(probeUpstreamBillingMock).not.toHaveBeenCalled()
  })

  describe('account scheduling threshold override', () => {
    const toggleSelector = '[data-testid="create-account-scheduling-threshold"]'
    const enabledSelector = '[data-testid="create-account-scheduling-threshold-enabled"]'
    const valueSelector = '[data-testid="create-account-scheduling-threshold-value"]'

    it('is hidden for OAuth-based creation, which never writes the threshold', async () => {
      const wrapper = mountModal()
      await selectButtonByText(wrapper, 'OpenAI')
      expect(wrapper.find(toggleSelector).exists()).toBe(false)

      await selectButtonByText(wrapper, 'API Key')
      expect(wrapper.find(toggleSelector).exists()).toBe(true)
    })

    it('writes the threshold into credentials for API key accounts', async () => {
      const wrapper = mountModal()
      await selectButtonByText(wrapper, 'OpenAI')
      await selectButtonByText(wrapper, 'API Key')
      await wrapper.get(enabledSelector).setValue(true)
      await wrapper.get(valueSelector).setValue(80)
      await wrapper.get('form#create-account-form input[type="text"]').setValue('threshold account')
      await wrapper.get('form#create-account-form input[type="password"]').setValue('test-api-key')
      await wrapper.get('form#create-account-form').trigger('submit.prevent')
      await flushPromises()

      expect(createAccountMock).toHaveBeenCalledTimes(1)
      expect(createAccountMock.mock.calls[0]?.[0]?.credentials?.account_scheduling_threshold).toBe(80)
    })

    it('does not carry the previous value over to the next created account', async () => {
      const wrapper = mountModal()
      await selectButtonByText(wrapper, 'OpenAI')
      await selectButtonByText(wrapper, 'API Key')
      await wrapper.get(enabledSelector).setValue(true)
      await wrapper.get(valueSelector).setValue(80)

      await wrapper.setProps({ show: false })
      await wrapper.setProps({ show: true })
      await selectButtonByText(wrapper, 'OpenAI')
      await selectButtonByText(wrapper, 'API Key')

      expect((wrapper.get(enabledSelector).element as HTMLInputElement).checked).toBe(false)
      await wrapper.get(enabledSelector).setValue(true)
      expect((wrapper.get(valueSelector).element as HTMLInputElement).value).toBe('100')
    })
  })

  it('submits OpenCode Zen default protocol rules with adaptive endpoints', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenCode')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('oc')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-opencode-zen')

    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.credentials).toMatchObject({
      account_mode: 'zen',
      api_protocol: 'adaptive',
      base_url: 'https://opencode.ai/zen/v1',
      api_base_urls: {
        chat_completions: 'https://opencode.ai/zen/v1',
        anthropic: 'https://opencode.ai/zen',
        responses: 'https://opencode.ai/zen/v1'
      },
      protocol_rules: [
        { pattern: 'grok-*', protocol: 'responses' },
        { pattern: 'gpt-*', protocol: 'responses' },
        { pattern: 'muse-spark-*', protocol: 'responses' },
        { pattern: 'claude-*', protocol: 'anthropic' },
        { pattern: 'qwen3.8-max', protocol: 'chat_completions' },
        { pattern: 'qwen*', protocol: 'anthropic' }
      ]
    })
  })

  it('submits OpenCode GO endpoints after switching account type', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenCode')
    await selectButtonByText(wrapper, 'admin.accounts.opencodeGo.accountMode.go')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('oc-go')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-opencode-go')

    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.credentials).toMatchObject({
      account_mode: 'go',
      api_protocol: 'adaptive',
      base_url: 'https://opencode.ai/zen/go/v1',
      api_base_urls: {
        chat_completions: 'https://opencode.ai/zen/go/v1',
        anthropic: 'https://opencode.ai/zen/go',
        responses: 'https://opencode.ai/zen/go/v1'
      },
      protocol_rules: [
        { pattern: 'grok-*', protocol: 'responses' },
        { pattern: 'gpt-*', protocol: 'responses' },
        { pattern: 'muse-spark-*', protocol: 'responses' },
        { pattern: 'minimax-*', protocol: 'anthropic' },
        { pattern: 'qwen*', protocol: 'anthropic' }
      ]
    })
  })

  describe('providers using the generic form', () => {
    const serverOnlyProviders = {
      platforms: [
        ...BUILTIN_PLATFORM_CATALOG.platforms,
        {
          id: 'acme_router',
          display_name: 'Acme Router',
          gateway: 'openai',
          cn_provider: false,
          multi_protocol: {
            default_mode: 'standard',
            routing: 'by_model',
            modes: [
              {
                mode: 'standard',
                base_urls: {
                  chat_completions: 'https://api.acme-router.example/provider/v1',
                  anthropic: 'https://api.acme-router.example/provider',
                },
                protocol_rules: [{ pattern: 'claude-*', protocol: 'anthropic' }],
              },
              {
                mode: 'team',
                base_urls: {
                  chat_completions: 'https://team.acme-router.example/provider/v1',
                  anthropic: 'https://team.acme-router.example/provider',
                },
                protocol_rules: [{ pattern: 'sonnet-*', protocol: 'anthropic' }],
              },
            ],
          },
        },
        {
          id: 'acme_chat',
          display_name: 'Acme Chat',
          gateway: 'openai',
          cn_provider: false,
          multi_protocol: {
            default_mode: 'pass',
            routing: 'by_inbound',
            modes: [{ mode: 'pass', base_urls: { chat_completions: 'https://api.acme-chat.example/v1' } }],
          },
        },
      ],
      composite_precedence: [...BUILTIN_PLATFORM_CATALOG.composite_precedence, 'acme_router', 'acme_chat'],
    }

    beforeEach(() => {
      setPlatformCatalog(serverOnlyProviders)
    })

    afterEach(() => {
      resetPlatformCatalog()
    })

    it('creates a by-model provider account from its profile defaults', async () => {
      const wrapper = mountModal()
      await wrapper.get('[data-testid="platform-button-acme_router"]').trigger('click')
      await wrapper.get('form#create-account-form input[type="text"]').setValue('cc')
      await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-cc')

      await wrapper.get('form#create-account-form').trigger('submit.prevent')
      await flushPromises()

      expect(createAccountMock).toHaveBeenCalledTimes(1)
      const payload = createAccountMock.mock.calls[0]?.[0]
      expect(payload?.platform).toBe('acme_router')
      expect(payload?.type).toBe('apikey')
      expect(payload?.credentials).toMatchObject({
        api_key: 'sk-cc',
        account_mode: 'standard',
        api_protocol: 'adaptive',
        base_url: 'https://api.acme-router.example/provider/v1',
        api_base_urls: {
          chat_completions: 'https://api.acme-router.example/provider/v1',
          anthropic: 'https://api.acme-router.example/provider',
        },
        protocol_rules: [{ pattern: 'claude-*', protocol: 'anthropic' }],
      })
      // 该供应商没有原生 Responses 端点，不下发 responses 基址。
      expect(payload?.credentials?.api_base_urls).not.toHaveProperty('responses')
      // 没有内置模型列表时不预填白名单，新账号不限制模型。
      expect(payload?.credentials).not.toHaveProperty('model_mapping')
    })

    it('switches endpoints and default rules with the provider mode', async () => {
      const wrapper = mountModal()
      await wrapper.get('[data-testid="platform-button-acme_router"]').trigger('click')
      await wrapper.get('[data-testid="generic-account-mode"]').findAll('button')[1].trigger('click')
      await wrapper.get('form#create-account-form input[type="text"]').setValue('cc-team')
      await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-cc')

      await wrapper.get('form#create-account-form').trigger('submit.prevent')
      await flushPromises()

      expect(createAccountMock.mock.calls[0]?.[0]?.credentials).toMatchObject({
        account_mode: 'team',
        base_url: 'https://team.acme-router.example/provider/v1',
        api_base_urls: {
          chat_completions: 'https://team.acme-router.example/provider/v1',
          anthropic: 'https://team.acme-router.example/provider',
        },
        protocol_rules: [{ pattern: 'sonnet-*', protocol: 'anthropic' }],
      })
    })

    it('creates a by-inbound provider account without protocol rules', async () => {
      const wrapper = mountModal()
      await wrapper.get('[data-testid="platform-button-acme_chat"]').trigger('click')
      // 单一接入模式时不显示模式选择。
      expect(wrapper.find('[data-testid="generic-account-mode"]').exists()).toBe(false)
      await wrapper.get('form#create-account-form input[type="text"]').setValue('acme-chat')
      await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-acme-chat')

      await wrapper.get('form#create-account-form').trigger('submit.prevent')
      await flushPromises()

      const credentials = createAccountMock.mock.calls[0]?.[0]?.credentials
      expect(credentials).toMatchObject({
        account_mode: 'pass',
        api_protocol: 'adaptive',
        base_url: 'https://api.acme-chat.example/v1',
        api_base_urls: { chat_completions: 'https://api.acme-chat.example/v1' },
      })
      expect(credentials).not.toHaveProperty('protocol_rules')
    })

    it('falls back to the Kimi default mode after a server-only provider', async () => {
      const wrapper = mountModal()
      await wrapper.get('[data-testid="platform-button-acme_router"]').trigger('click')
      await selectButtonByText(wrapper, 'Kimi')
      await wrapper.get('form#create-account-form input[type="text"]').setValue('kimi')
      await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-kimi')

      await wrapper.get('form#create-account-form').trigger('submit.prevent')
      await flushPromises()

      expect(createAccountMock.mock.calls[0]?.[0]?.credentials).toMatchObject({
        account_mode: 'payg',
        base_url: 'https://api.moonshot.cn/v1',
      })
      expect(createAccountMock.mock.calls[0]?.[0]?.credentials).not.toHaveProperty('protocol_rules')
    })
  })

  it('groups the aggregators on their own row below the CN providers', () => {
    const wrapper = mountModal()
    const labels = (testid: string) =>
      wrapper.get(`[data-testid="${testid}"]`).findAll('button').map(button => button.text().trim())
    expect(labels('platform-row-cn')).toEqual(['Kimi', 'Zhipu GLM', 'DeepSeek', 'MiniMax'])
    expect(labels('platform-row-aggregators')).toEqual(['OpenCode', 'Command Code', 'Cline', 'Ollama'])
    // Ollama Cloud 有专属表单（双额度模式），不得再由平台清单生成一个通用按钮。
    expect(wrapper.find('[data-testid="platform-button-ollama_cloud"]').exists()).toBe(false)
  })

  it('creates a Cline account without an account type and with only the Chat Completions endpoint', async () => {
    const wrapper = mountModal()
    await wrapper.get('[data-testid="platform-button-cline"]').trigger('click')
    // 积分与 ClinePass 共用同一个 Key，按模型计费，不需要选择账号类型。
    expect(wrapper.find('[data-testid="generic-account-mode"]').exists()).toBe(false)
    await wrapper.get('form#create-account-form input[type="text"]').setValue('cline')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-cline')

    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    const payload = createAccountMock.mock.calls[0]?.[0]
    expect(payload?.platform).toBe('cline')
    expect(payload?.credentials).toMatchObject({
      account_mode: 'payg',
      api_protocol: 'adaptive',
      base_url: 'https://api.cline.bot/api/v1',
      api_base_urls: { chat_completions: 'https://api.cline.bot/api/v1' },
    })
    expect(payload?.credentials).not.toHaveProperty('protocol_rules')
    expect(payload?.credentials?.api_base_urls).not.toHaveProperty('responses')
    expect(payload?.credentials?.api_base_urls).not.toHaveProperty('anthropic')
  })

  it('submits adaptive Kimi protocol endpoints', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'Kimi')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('Kimi adaptive')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-kimi')

    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.credentials).toMatchObject({
      account_mode: 'payg',
      api_protocol: 'adaptive',
      base_url: 'https://api.moonshot.cn/v1',
      api_base_urls: {
        chat_completions: 'https://api.moonshot.cn/v1',
        anthropic: 'https://api.moonshot.cn/anthropic',
        responses: 'https://api.moonshot.cn/v1'
      }
    })
  })

  it('submits adaptive Kimi Coding Plan Responses endpoint', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'Kimi')
    await selectButtonByText(wrapper, 'admin.accounts.cnProviders.accountMode.coding')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('Kimi coding')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-kimi-coding')

    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.credentials).toMatchObject({
      account_mode: 'coding',
      api_protocol: 'adaptive',
      base_url: 'https://api.kimi.com/coding/v1',
      api_base_urls: {
        chat_completions: 'https://api.kimi.com/coding/v1',
        anthropic: 'https://api.kimi.com/coding',
        responses: 'https://api.kimi.com/coding/v1'
      }
    })
  })

  it('submits adaptive MiniMax protocol endpoints', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'MiniMax')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('MiniMax adaptive')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-minimax')

    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.credentials).toMatchObject({
      account_mode: 'payg',
      api_protocol: 'adaptive',
      base_url: 'https://api.minimaxi.com/v1',
      api_base_urls: {
        chat_completions: 'https://api.minimaxi.com/v1',
        anthropic: 'https://api.minimaxi.com/anthropic',
        responses: 'https://api.minimaxi.com/v1'
      }
    })
  })

  it('uses the edited adaptive Chat endpoint when previewing upstream models', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'Kimi')
    await wrapper
      .get('[data-testid="cn-adaptive-base-url-chat_completions"]')
      .setValue('https://relay.example.com/v1')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-relay')

    expect(wrapper.getComponent(ModelWhitelistSelectorStub).props('syncCredentials')).toMatchObject({
      platform: 'kimi',
      type: 'apikey',
      base_url: 'https://relay.example.com/v1',
      api_key: 'sk-relay'
    })
  })

  it('exposes Agent Identity in the OpenAI authorization methods', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('OpenAI account')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')

    const flow = wrapper.getComponent(OAuthAuthorizationFlowStub)
    expect(flow.props('showManualOption')).toBe(true)
    expect(flow.props('showCodexSessionImportOption')).toBe(true)
    expect(flow.props('showAgentIdentityOption')).toBe(true)
    expect(flow.props('showCodexPatOption')).toBe(true)
    expect(flow.props('initialInputMethod')).toBe('manual')
  })

  it.each([
    ['camelCase', { authMode: 'agentIdentity', agentIdentity: { agentRuntimeId: 'runtime' } }],
    ['nested identity without auth_mode', { agent_identity: { agent_runtime_id: 'runtime' } }],
  ])('accepts backend-compatible %s Agent Identity imports', async (_name, content) => {
    const wrapper = await openCodexImportStep()
    const flow = wrapper.getComponent(OAuthAuthorizationFlowStub)
    flow.vm.inputMethod = 'agent_identity'

    flow.vm.$emit('import-codex-session', JSON.stringify(content))
    await flushPromises()

    expect(importCodexSessionMock).toHaveBeenCalledTimes(1)
  })

  it('sends true explicitly when OpenAI long-context billing is enabled', async () => {
    await submitApiKeyAccount('openai', true)

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.extra?.openai_long_context_billing_enabled).toBe(true)
  })

  it('submits owner and dedicated credential disclosure for an OpenAI API key account', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    await wrapper.get('[data-tour="account-form-name"]').setValue('Dedicated video account')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('test-api-key')
    await wrapper.get('[data-testid="create-video-owner-user-id"]').setValue('42')
    await wrapper.get('[data-testid="create-video-disclosure-policy"]').setValue('dedicated_credentials')

    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]).toEqual(expect.objectContaining({
      video_owner_user_id: 42,
      video_disclosure_policy: 'dedicated_credentials'
    }))
  })

  it('does not create an account when dedicated credential disclosure has no owner', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    await wrapper.get('[data-tour="account-form-name"]').setValue('Invalid dedicated account')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('test-api-key')
    await wrapper.get('[data-testid="create-video-disclosure-policy"]').setValue('dedicated_credentials')

    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).not.toHaveBeenCalled()
    expect(showErrorMock).toHaveBeenCalledWith('admin.accounts.openai.videoDedicatedOwnerRequired')
  })

  it('omits the OpenAI setting for non-OpenAI account creation', async () => {
    await submitApiKeyAccount('anthropic')

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.extra?.openai_long_context_billing_enabled).toBeUndefined()
    // 上游倍率探测已放宽到全部 API-key 平台：非 OpenAI 平台与 OpenAI 一致，默认开启。
    expect(createAccountMock.mock.calls[0]?.[0]?.upstream_billing_probe_enabled).toBe(true)
  })

  it('sends an explicit disabled state when the non-OpenAI create toggle is turned off', async () => {
    await submitApiKeyAccount('anthropic', false, true)

    expect(createAccountMock.mock.calls[0]?.[0]?.upstream_billing_probe_enabled).toBe(false)
  })

  it('preserves Antigravity account options for every refresh token imported', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'Antigravity')
    await wrapper.get('[data-tour="account-form-name"]').setValue('Antigravity import')
    for (const option of ['mixedScheduling', 'allowOverages']) {
      const label = wrapper.findAll('label').find(label => label.text() === `admin.accounts.${option}`)
      if (!label) throw new Error(`Missing ${option} checkbox`)
      await label.get('input').setValue(true)
    }
    await wrapper.get('[data-testid="upstream-request-id-header"]').setValue('x-trace-id')
    await wrapper.get('#create-account-form').trigger('submit.prevent')
    await flushPromises()
    wrapper.getComponent(OAuthAuthorizationFlowStub).vm.$emit('validate-refresh-token', 'test-one\ntest-two')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(2)
    for (const [payload] of createAccountMock.mock.calls) {
      expect(payload.extra).toEqual({
        mixed_scheduling: true,
        allow_overages: true,
        upstream_request_id_header: 'x-trace-id',
      })
    }
    wrapper.unmount()
  })

  it('antigravity upstream 创建默认携带上游倍率探测开关', async () => {
    // antigravity upstream 走独立创建 helper，
    // 也必须与其余 API-key 平台一样默认开启探测并传递开关。
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'Antigravity')
    await selectButtonByText(wrapper, 'admin.accounts.types.antigravityApikey')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('antigravity relay')
    const baseInput = wrapper
      .findAll('input')
      .find((candidate) => candidate.attributes('placeholder') === 'https://cloudcode-pa.googleapis.com')
    expect(baseInput).toBeDefined()
    await baseInput?.setValue('https://relay.example')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-upstream')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    const payload = createAccountMock.mock.calls[0]?.[0]
    expect(payload?.platform).toBe('antigravity')
    expect(payload?.type).toBe('apikey')
    expect(payload?.upstream_billing_probe_enabled).toBe(true)
    expect(probeUpstreamBillingMock).toHaveBeenCalledWith(42)
  })

  it('submits Zhipu API key credentials with account mode and a single base URL', async () => {
    createAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    createAccountMock.mockResolvedValue({ id: 2 })

    const wrapper = mountModal()

    expect(wrapper.find('[data-testid="create-platform-glm"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="create-platform-zhipu"]').exists()).toBe(true)

    await wrapper.get('[data-tour="account-form-name"]').setValue('Zhipu PayG')
    await wrapper.get('[data-testid="create-platform-zhipu"]').trigger('click')
    await wrapper.get('[data-testid="cn-api-protocol-chat_completions"]').trigger('click')
    expect(wrapper.text()).toContain('admin.accounts.apiKeyHint')
    expect(wrapper.find('[data-testid="cn-base-url"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="cn-api-key"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="glm-anthropic-base-url"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="model-whitelist-selector"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="model-whitelist-platform"]').text()).toBe('zhipu')

    await wrapper.get('[data-testid="cn-api-key"]').setValue('sk-zhipu-test')
    await wrapper.get('[data-testid="cn-base-url"]').setValue('https://custom.example/zhipu')
    await wrapper.get('[data-testid="select-models"]').trigger('click')
    expect(wrapper.get('[data-testid="model-whitelist-value"]').text()).toBe('GLM-4.7')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    const payload = createAccountMock.mock.calls[0]?.[0]
    expect(payload).toEqual(expect.objectContaining({
      name: 'Zhipu PayG',
      platform: 'zhipu',
      type: 'apikey',
      credentials: expect.objectContaining({
        api_key: 'sk-zhipu-test',
        account_mode: 'payg',
        api_protocol: 'chat_completions',
        base_url: 'https://custom.example/zhipu',
        model_mapping: {
          'GLM-4.7': 'GLM-4.7'
        }
      })
    }))
    expect(Object.keys(payload.credentials).sort()).toEqual(['account_mode', 'api_key', 'api_protocol', 'base_url', 'model_mapping'])
    expect(payload.credentials.base_url_anthropic).toBeUndefined()
    expect(payload.credentials.base_url_openai).toBeUndefined()
    expect(payload.extra?.quota_limit).toBeUndefined()
    expect(payload.extra?.quota_daily_limit).toBeUndefined()
    expect(payload.extra?.quota_weekly_limit).toBeUndefined()
    expect(payload.extra?.openai_long_context_billing_enabled).toBeUndefined()
    expect(payload.upstream_billing_probe_enabled).toBe(true)
    expect(checkMixedChannelRiskMock).not.toHaveBeenCalled()
  })

  it('submits Kimi API key credentials with an explicit custom model mapping', async () => {
    createAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    createAccountMock.mockResolvedValue({ id: 3 })

    const wrapper = mountModal()

    expect(wrapper.find('[data-testid="create-platform-kimi"]').exists()).toBe(true)

    await wrapper.get('[data-tour="account-form-name"]').setValue('Kimi Coding')
    await wrapper.get('[data-testid="create-platform-kimi"]').trigger('click')
    await wrapper.get('[data-testid="cn-api-protocol-chat_completions"]').trigger('click')
    expect(wrapper.text()).toContain('admin.accounts.kimi.apiKeyHint')
    expect(wrapper.find('[data-testid="cn-base-url"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="kimi-anthropic-base-url"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="model-whitelist-selector"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="model-whitelist-platform"]').text()).toBe('kimi')

    await wrapper.get('[data-testid="cn-api-key"]').setValue('sk-kimi-test')
    await wrapper.get('[data-testid="cn-base-url"]').setValue('https://custom.example/kimi')
    const mappingModeButton = wrapper.findAll('button').find((button) => button.text().includes('admin.accounts.modelMapping'))
    expect(mappingModeButton).toBeDefined()
    await mappingModeButton!.trigger('click')
    const addMappingButton = wrapper.findAll('button').find((button) => button.text().includes('admin.accounts.addMapping'))
    expect(addMappingButton).toBeDefined()
    await addMappingButton!.trigger('click')
    await wrapper.get('input[placeholder="admin.accounts.requestModel"]').setValue('kimi-latest')
    await wrapper.get('input[placeholder="admin.accounts.actualModel"]').setValue('kimi-future-model')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    const payload = createAccountMock.mock.calls[0]?.[0]
    expect(payload).toEqual(expect.objectContaining({
      name: 'Kimi Coding',
      platform: 'kimi',
      type: 'apikey',
      credentials: expect.objectContaining({
        api_key: 'sk-kimi-test',
        account_mode: 'payg',
        api_protocol: 'chat_completions',
        base_url: 'https://custom.example/kimi',
        model_mapping: {
          'kimi-latest': 'kimi-future-model'
        }
      })
    }))
    expect(Object.keys(payload.credentials).sort()).toEqual(['account_mode', 'api_key', 'api_protocol', 'base_url', 'model_mapping'])
    expect(payload.credentials.base_url_anthropic).toBeUndefined()
    expect(payload.credentials.base_url_openai).toBeUndefined()
    expect(checkMixedChannelRiskMock).not.toHaveBeenCalled()
  })

  it('submits DeepSeek API key credentials with an explicit custom model mapping', async () => {
    createAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    createAccountMock.mockResolvedValue({ id: 4 })

    const wrapper = mountModal()

    expect(wrapper.find('[data-testid="create-platform-deepseek"]').exists()).toBe(true)

    await wrapper.get('[data-tour="account-form-name"]').setValue('DeepSeek Gateway')
    await wrapper.get('[data-testid="create-platform-deepseek"]').trigger('click')
    await wrapper.get('[data-testid="cn-api-protocol-chat_completions"]').trigger('click')
    expect(wrapper.text()).toContain('admin.accounts.deepseek.apiKeyHint')
    expect(wrapper.find('[data-testid="cn-base-url"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="deepseek-anthropic-base-url"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="model-whitelist-selector"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="model-whitelist-platform"]').text()).toBe('deepseek')

    await wrapper.get('[data-testid="cn-api-key"]').setValue('sk-deepseek-test')
    await wrapper.get('[data-testid="cn-base-url"]').setValue('https://custom.example/deepseek')
    const mappingModeButton = wrapper.findAll('button').find((button) => button.text().includes('admin.accounts.modelMapping'))
    expect(mappingModeButton).toBeDefined()
    await mappingModeButton!.trigger('click')
    const addMappingButton = wrapper.findAll('button').find((button) => button.text().includes('admin.accounts.addMapping'))
    expect(addMappingButton).toBeDefined()
    await addMappingButton!.trigger('click')
    await wrapper.get('input[placeholder="admin.accounts.requestModel"]').setValue('deepseek-latest')
    await wrapper.get('input[placeholder="admin.accounts.actualModel"]').setValue('deepseek-future-model')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    const payload = createAccountMock.mock.calls[0]?.[0]
    expect(payload).toEqual(expect.objectContaining({
      name: 'DeepSeek Gateway',
      platform: 'deepseek',
      type: 'apikey',
      credentials: expect.objectContaining({
        api_key: 'sk-deepseek-test',
        account_mode: 'payg',
        api_protocol: 'chat_completions',
        base_url: 'https://custom.example/deepseek',
        model_mapping: {
          'deepseek-latest': 'deepseek-future-model'
        }
      })
    }))
    expect(Object.keys(payload.credentials).sort()).toEqual(['account_mode', 'api_key', 'api_protocol', 'base_url', 'model_mapping'])
    expect(payload.credentials.base_url_anthropic).toBeUndefined()
    expect(payload.credentials.base_url_openai).toBeUndefined()
    expect(checkMixedChannelRiskMock).not.toHaveBeenCalled()
  })

  it('submits Windsurf API key credentials with a single reverse-proxy base URL', async () => {
    createAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    createAccountMock.mockResolvedValue({ id: 5 })

    const wrapper = mountModal()

    expect(wrapper.find('[data-testid="create-platform-windsurf"]').exists()).toBe(true)

    await wrapper.get('[data-tour="account-form-name"]').setValue('Windsurf Gateway')
    await wrapper.get('[data-testid="create-platform-windsurf"]').trigger('click')
    expect(wrapper.text()).toContain('admin.accounts.windsurf.apiKeyHint')
    expect(wrapper.find('[data-testid="windsurf-base-url"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="model-whitelist-selector"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="model-whitelist-platform"]').text()).toBe('windsurf')
    expect(wrapper.find('[data-testid="quota-limit-card"]').exists()).toBe(false)

    await wrapper.get('[data-testid="windsurf-api-key"]').setValue('sk-windsurf-test')
    await wrapper.get('[data-testid="windsurf-base-url"]').setValue('https://custom.example/windsurf')
    await wrapper.get('[data-testid="select-models"]').trigger('click')
    expect(wrapper.get('[data-testid="model-whitelist-value"]').text()).toBe('claude-sonnet-4.6')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    const payload = createAccountMock.mock.calls[0]?.[0]
    expect(payload).toEqual(expect.objectContaining({
      name: 'Windsurf Gateway',
      platform: 'windsurf',
      type: 'apikey',
      credentials: expect.objectContaining({
        api_key: 'sk-windsurf-test',
        base_url: 'https://custom.example/windsurf',
        model_mapping: {
          'claude-sonnet-4.6': 'claude-sonnet-4.6'
        }
      })
    }))
    expect(Object.keys(payload.credentials).sort()).toEqual(['api_key', 'base_url', 'model_mapping'])
    expect(payload.credentials.base_url_anthropic).toBeUndefined()
    expect(payload.credentials.base_url_openai).toBeUndefined()
    expect(checkMixedChannelRiskMock).not.toHaveBeenCalled()
  })

  it('submits OpenCode API key credentials with a single chat_completions base URL', async () => {
    createAccountMock.mockReset()
    checkMixedChannelRiskMock.mockReset()
    createAccountMock.mockResolvedValue({ id: 6 })

    const wrapper = mountModal()

    expect(wrapper.find('[data-testid="platform-button-opencode_go"]').exists()).toBe(true)

    await wrapper.get('[data-tour="account-form-name"]').setValue('OpenCode Gateway')
    await wrapper.get('[data-testid="platform-button-opencode_go"]').trigger('click')
    await wrapper.get('[data-testid="cn-api-protocol-chat_completions"]').trigger('click')
    expect(wrapper.text()).toContain('admin.accounts.opencode.apiKeyHint')
    expect(wrapper.find('[data-testid="api-key-base-url"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="api-key-value"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="model-whitelist-selector"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="model-whitelist-platform"]').text()).toBe('opencode_go')
    expect(wrapper.find('[data-testid="quota-limit-card"]').exists()).toBe(false)

    await wrapper.get('[data-testid="api-key-value"]').setValue('sk-opencode-test')
    await wrapper.get('[data-testid="api-key-base-url"]').setValue('https://custom.example/opencode')
    await wrapper.get('[data-testid="select-models"]').trigger('click')
    expect(wrapper.get('[data-testid="model-whitelist-value"]').text()).toBe('opencode/gpt5-nano')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    const payload = createAccountMock.mock.calls[0]?.[0]
    expect(payload).toEqual(expect.objectContaining({
      name: 'OpenCode Gateway',
      platform: 'opencode_go',
      type: 'apikey',
      credentials: expect.objectContaining({
        api_key: 'sk-opencode-test',
        account_mode: 'zen',
        api_protocol: 'chat_completions',
        base_url: 'https://custom.example/opencode',
        model_mapping: {
          'opencode/gpt5-nano': 'opencode/gpt5-nano'
        }
      })
    }))
    expect(Object.keys(payload.credentials).sort()).toEqual([
      'account_mode',
      'api_key',
      'api_protocol',
      'base_url',
      'model_mapping',
      'protocol_rules'
    ])
    expect(payload.credentials.base_url_anthropic).toBeUndefined()
    expect(payload.credentials.base_url_openai).toBeUndefined()
    expect(checkMixedChannelRiskMock).not.toHaveBeenCalled()
  })

  describe('OpenAI billing compatibility and upstream probes', () => {
    beforeEach(() => {
      createAccountMock
        .mockReset()
        .mockResolvedValue({ id: 42, platform: 'openai', type: 'apikey' })
      checkMixedChannelRiskMock.mockReset().mockResolvedValue({ has_risk: false })
      probeUpstreamBillingMock.mockReset().mockResolvedValue({})
      importCodexSessionMock.mockReset().mockResolvedValue({
        created: 1,
        updated: 0,
        skipped: 0,
        failed: 0,
        errors: [],
        warnings: []
      })
      createOpenAICodexPATMock.mockReset().mockResolvedValue({})
    })

    it('sends false explicitly for normal OpenAI account creation by default', async () => {
      await submitApiKeyAccount('openai')

      expect(createAccountMock).toHaveBeenCalledTimes(1)
      expect(
        createAccountMock.mock.calls[0]?.[0]?.extra?.openai_long_context_billing_enabled
      ).toBe(false)
    })

    it('omits InternalRelay from a normal OpenAI API key account', async () => {
      await submitApiKeyAccount('openai')

      expect(createAccountMock).toHaveBeenCalledTimes(1)
      expect(createAccountMock.mock.calls[0]?.[0]?.extra).not.toHaveProperty('internal_relay')
    })

    it('submits InternalRelay for an OpenAI API key account using a loopback base URL', async () => {
      const wrapper = mountModal()
      await selectButtonByText(wrapper, 'OpenAI')
      await selectButtonByText(wrapper, 'API Key')
      await wrapper
        .get('form#create-account-form input[type="text"]')
        .setValue('OpenAI internal relay')
      await wrapper
        .get('input[placeholder="https://api.openai.com"]')
        .setValue('http://127.0.0.1:8080')
      await wrapper
        .get('form#create-account-form input[type="password"]')
        .setValue('test-api-key')
      const toggle = wrapper.get('[data-testid="openai-internal-relay-toggle"]')
      expect(toggle.attributes('aria-checked')).toBe('false')

      await toggle.trigger('click')
      await wrapper.get('form#create-account-form').trigger('submit.prevent')
      await flushPromises()

      expect(createAccountMock).toHaveBeenCalledTimes(1)
      expect(createAccountMock.mock.calls[0]?.[0]).toMatchObject({
        platform: 'openai',
        type: 'apikey',
        credentials: {
          base_url: 'http://127.0.0.1:8080'
        },
        extra: {
          internal_relay: true
        }
      })
    })

    it('shows InternalRelay for API key accounts across platforms', async () => {
      const wrapper = mountModal()
      await selectButtonByText(wrapper, 'OpenAI')

      expect(wrapper.find('[data-testid="openai-internal-relay-toggle"]').exists()).toBe(false)

      await selectButtonByText(wrapper, 'API Key')
      expect(wrapper.find('[data-testid="openai-internal-relay-toggle"]').exists()).toBe(true)

      const anthropicWrapper = mountModal()
      await selectButtonByText(anthropicWrapper, 'admin.accounts.claudeConsole')
      expect(anthropicWrapper.find('[data-testid="openai-internal-relay-toggle"]').exists()).toBe(true)
    })

    it('submits InternalRelay for an Anthropic API key account', async () => {
      const wrapper = mountModal()
      await selectButtonByText(wrapper, 'admin.accounts.claudeConsole')
      await wrapper
        .get('form#create-account-form input[type="text"]')
        .setValue('Anthropic internal relay')
      await wrapper
        .get('input[placeholder="https://api.anthropic.com"]')
        .setValue('http://127.0.0.1:8080')
      await wrapper
        .get('form#create-account-form input[type="password"]')
        .setValue('test-api-key')
      await wrapper.get('[data-testid="openai-internal-relay-toggle"]').trigger('click')
      await wrapper.get('form#create-account-form').trigger('submit.prevent')
      await flushPromises()

      expect(createAccountMock).toHaveBeenCalledTimes(1)
      expect(createAccountMock.mock.calls[0]?.[0]).toMatchObject({
        platform: 'anthropic',
        type: 'apikey',
        credentials: {
          base_url: 'http://127.0.0.1:8080'
        },
        extra: {
          internal_relay: true
        }
      })
    })

    it('shows the Codex namespace flatten toggle only for OpenAI OAuth accounts', async () => {
      const wrapper = mountModal()
      await selectButtonByText(wrapper, 'OpenAI')

      expect(
        wrapper.find('[data-testid="create-openai-flatten-namespaces-toggle"]').exists()
      ).toBe(true)

      await selectButtonByText(wrapper, 'API Key')
      expect(
        wrapper.find('[data-testid="create-openai-flatten-namespaces-toggle"]').exists()
      ).toBe(false)
    })

    it('enables upstream billing probes by default for new OpenAI API key accounts', async () => {
      await submitApiKeyAccount('openai')

      expect(createAccountMock.mock.calls[0]?.[0]?.upstream_billing_probe_enabled).toBe(true)
    })

    it('waits for the initial upstream billing probe before refreshing the account list', async () => {
      let resolveProbe: (() => void) | undefined
      probeUpstreamBillingMock.mockImplementationOnce(
        () =>
          new Promise<void>(resolve => {
            resolveProbe = resolve
          })
      )

      const wrapper = await submitApiKeyAccount('openai')

      expect(probeUpstreamBillingMock).toHaveBeenCalledWith(42)
      expect(wrapper.emitted('created')).toBeUndefined()

      resolveProbe?.()
      await flushPromises()

      expect(wrapper.emitted('created')).toHaveLength(1)
    })

    it('sends an explicit disabled state when the create toggle is turned off', async () => {
      await submitApiKeyAccount('openai', false, true)

      expect(createAccountMock.mock.calls[0]?.[0]?.upstream_billing_probe_enabled).toBe(false)
      expect(probeUpstreamBillingMock).not.toHaveBeenCalled()
    })

    it('exposes Agent Identity in the OpenAI authorization methods', async () => {
      const wrapper = mountModal()
      await selectButtonByText(wrapper, 'OpenAI')
      await wrapper.get('form#create-account-form input[type="text"]').setValue('OpenAI account')
      await wrapper.get('form#create-account-form').trigger('submit.prevent')

      const flow = wrapper.getComponent(OAuthAuthorizationFlowStub)
      expect(flow.props('showManualOption')).toBe(true)
      expect(flow.props('showCodexSessionImportOption')).toBe(true)
      expect(flow.props('showAgentIdentityOption')).toBe(true)
      expect(flow.props('showCodexPatOption')).toBe(true)
      expect(flow.props('initialInputMethod')).toBe('manual')
    })

    it.each([
      ['camelCase', { authMode: 'agentIdentity', agentIdentity: { agentRuntimeId: 'runtime' } }],
      ['nested identity without auth_mode', { agent_identity: { agent_runtime_id: 'runtime' } }]
    ])('accepts backend-compatible %s Agent Identity imports', async (_name, content) => {
      const wrapper = await openCodexImportStep()
      const flow = wrapper.getComponent(OAuthAuthorizationFlowStub)
      flow.vm.inputMethod = 'agent_identity'

      flow.vm.$emit('import-codex-session', JSON.stringify(content))
      await flushPromises()

      expect(importCodexSessionMock).toHaveBeenCalledTimes(1)
    })

    it('sends true explicitly when OpenAI long-context billing is enabled', async () => {
      await submitApiKeyAccount('openai', true)

      expect(createAccountMock).toHaveBeenCalledTimes(1)
      expect(
        createAccountMock.mock.calls[0]?.[0]?.extra?.openai_long_context_billing_enabled
      ).toBe(true)
    })

    it('omits the OpenAI setting and enables probes for non-OpenAI API keys', async () => {
      await submitApiKeyAccount('anthropic')

      expect(createAccountMock).toHaveBeenCalledTimes(1)
      expect(
        createAccountMock.mock.calls[0]?.[0]?.extra?.openai_long_context_billing_enabled
      ).toBeUndefined()
      expect(createAccountMock.mock.calls[0]?.[0]?.upstream_billing_probe_enabled).toBe(true)
    })

    it('can disable probes for a non-OpenAI API key account', async () => {
      await submitApiKeyAccount('anthropic', false, true)

      expect(createAccountMock.mock.calls[0]?.[0]?.upstream_billing_probe_enabled).toBe(false)
    })

    it('leaves Codex session import billing ownership to the backend', async () => {
      const wrapper = await openCodexImportStep()
      await wrapper.get('[data-testid="import-codex-session"]').trigger('click')
      await flushPromises()

      expect(importCodexSessionMock).toHaveBeenCalledTimes(1)
      expect(
        importCodexSessionMock.mock.calls[0]?.[0]?.extra?.openai_long_context_billing_enabled
      ).toBeUndefined()
    })

    it('leaves Codex PAT import billing ownership to the backend', async () => {
      const wrapper = await openCodexImportStep()
      await wrapper.get('[data-testid="import-codex-pat"]').trigger('click')
      await flushPromises()

      expect(createOpenAICodexPATMock).toHaveBeenCalledTimes(1)
      expect(
        createOpenAICodexPATMock.mock.calls[0]?.[0]?.extra?.openai_long_context_billing_enabled
      ).toBeUndefined()
    })

    it.each([
      ['session', 'import-codex-session'],
      ['PAT', 'import-codex-pat']
    ])('passes explicit long-context choices to Codex %s imports', async (_name, testId) => {
      const enabledWrapper = await openCodexImportStep(1)
      await enabledWrapper.get(`[data-testid="${testId}"]`).trigger('click')
      await flushPromises()

      const targetMock = testId === 'import-codex-session'
        ? importCodexSessionMock
        : createOpenAICodexPATMock
      expect(targetMock.mock.calls.at(-1)?.[0]?.extra?.openai_long_context_billing_enabled).toBe(
        true
      )

      targetMock.mockClear()
      const disabledWrapper = await openCodexImportStep(2)
      await disabledWrapper.get(`[data-testid="${testId}"]`).trigger('click')
      await flushPromises()

      expect(targetMock.mock.calls.at(-1)?.[0]?.extra?.openai_long_context_billing_enabled).toBe(
        false
      )
    })
  })
})

describe('CreateAccountModal gemini explicit cache upstream switch', () => {
  beforeEach(() => {
    authIsSimpleMode.value = true
    createAccountMock.mockReset().mockResolvedValue({ id: 43, platform: 'gemini', type: 'apikey' })
    probeUpstreamBillingMock.mockReset().mockResolvedValue({})
    syncUpstreamModelsMock.mockReset().mockResolvedValue({ models: [], metadata: {} })
  })

  it('only offers the switch for a custom base url and sends it on create', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'Gemini')
    await selectButtonByText(wrapper, 'admin.accounts.gemini.accountType.apiKeyTitle')
    expect(wrapper.find('[data-testid="explicit-cache-upstream-section"]').exists()).toBe(false)

    const baseUrlInput = wrapper
      .findAll('form#create-account-form input[type="text"]')
      .find((input) => (input.element as HTMLInputElement).value === 'https://generativelanguage.googleapis.com')
    expect(baseUrlInput).toBeDefined()
    await baseUrlInput!.setValue('https://upstream.example.com')
    expect(wrapper.find('[data-testid="explicit-cache-upstream-section"]').exists()).toBe(true)

    await wrapper.get('[data-testid="explicit-cache-upstream-toggle"]').trigger('click')
    await wrapper.get('[data-testid="explicit-cache-upstream-max-ttl"]').setValue('1800')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('gemini upstream gateway')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-upstream')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.credentials).toMatchObject({
      base_url: 'https://upstream.example.com',
      explicit_cache_upstream: true,
      explicit_cache_upstream_max_ttl_seconds: 1800
    })
  })

  it('only offers the AI Studio tier for the official base url', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'Gemini')
    await selectButtonByText(wrapper, 'admin.accounts.gemini.accountType.apiKeyTitle')
    expect(wrapper.find('[data-testid="gemini-oauth-tier"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="gemini-apikey-note"]').exists()).toBe(true)
    await wrapper.get('[data-testid="gemini-apikey-tier"]').setValue('aistudio_paid')

    const baseUrlInput = wrapper
      .findAll('form#create-account-form input[type="text"]')
      .find((input) => (input.element as HTMLInputElement).value === 'https://generativelanguage.googleapis.com')
    expect(baseUrlInput).toBeDefined()
    await baseUrlInput!.setValue('https://upstream.example.com')
    expect(wrapper.find('[data-testid="gemini-apikey-tier"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="gemini-apikey-note"]').exists()).toBe(false)

    await wrapper.get('form#create-account-form input[type="text"]').setValue('gemini relay')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-upstream')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    const credentials = createAccountMock.mock.calls[0]?.[0]?.credentials
    expect(credentials).toMatchObject({ base_url: 'https://upstream.example.com' })
    expect(credentials).not.toHaveProperty('tier_id')
  })

  it('shows the OAuth tier fallback only on the OAuth form', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'Gemini')
    await selectButtonByText(wrapper, 'admin.accounts.gemini.accountType.oauthTitle')
    expect(wrapper.find('[data-testid="gemini-oauth-tier"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="gemini-apikey-note"]').exists()).toBe(false)
  })

  it('keeps the selected AI Studio tier for the official base url', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'Gemini')
    await selectButtonByText(wrapper, 'admin.accounts.gemini.accountType.apiKeyTitle')
    await wrapper.get('[data-testid="gemini-apikey-tier"]').setValue('aistudio_paid')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('gemini official')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('AIza-official')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.credentials).toMatchObject({
      base_url: 'https://generativelanguage.googleapis.com',
      tier_id: 'aistudio_paid'
    })
  })
})

describe('CreateAccountModal Vertex API key auth', () => {
  beforeEach(() => {
    authIsSimpleMode.value = true
    createAccountMock.mockReset().mockResolvedValue({ id: 44, platform: 'gemini', type: 'service_account' })
    probeUpstreamBillingMock.mockReset().mockResolvedValue({})
    syncUpstreamModelsMock.mockReset().mockResolvedValue({ models: [], metadata: {} })
  })

  async function openGeminiVertexApiKeyForm() {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'Gemini')
    await selectButtonByText(wrapper, 'admin.accounts.vertexLabel')
    await wrapper.get('[data-testid="vertex-auth-mode-apikey"]').setValue(true)
    await wrapper.get('form#create-account-form input[type="text"]').setValue('vertex api key account')
    await wrapper.get('[data-testid="vertex-api-key-input"]').setValue(' vertex-key ')
    return wrapper
  }

  it('creates a Gemini Vertex account with API key auth and no project for the express endpoint', async () => {
    const wrapper = await openGeminiVertexApiKeyForm()
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    const payload = createAccountMock.mock.calls[0]?.[0]
    expect(payload?.platform).toBe('gemini')
    expect(payload?.type).toBe('service_account')
    expect(payload?.credentials).toEqual({
      auth_mode: 'apikey',
      api_key: 'vertex-key',
      location: 'global',
      tier_id: 'vertex'
    })
  })

  it('sends the project id when an API key account targets a project endpoint', async () => {
    const wrapper = await openGeminiVertexApiKeyForm()
    await wrapper.get('[data-testid="vertex-api-key-project-id-input"]').setValue(' my-project ')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock.mock.calls[0]?.[0]?.credentials).toMatchObject({
      auth_mode: 'apikey',
      api_key: 'vertex-key',
      project_id: 'my-project',
      location: 'global'
    })
  })

  it('keeps Anthropic Vertex accounts on Service Account JSON only', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'admin.accounts.vertexLabel')
    expect(wrapper.find('[data-testid="vertex-auth-mode-apikey"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="vertex-api-key-input"]').exists()).toBe(false)
  })
})

describe('CreateAccountModal Ollama Cloud protocol and quota mode', () => {
  beforeEach(() => {
    createAccountMock.mockReset().mockResolvedValue({ id: 42, platform: 'ollama_cloud', type: 'apikey' })
  })

  afterEach(() => {
    vi.clearAllMocks()
  })

  async function selectOllamaCloudPlatform(wrapper: ReturnType<typeof mountModal>) {
    await selectButtonByText(wrapper, 'Ollama')
  }

  it('shows the protocol selector with adaptive defaults when Ollama Cloud is selected', async () => {
    const wrapper = mountModal()
    await selectOllamaCloudPlatform(wrapper)

    // 协议选择器出现且默认 adaptive（adaptive 区渲染三个原生端点输入框）
    expect(wrapper.findAll('button').some((b) => b.text().includes('admin.accounts.cnProviders.apiProtocol.adaptive'))).toBe(true)
    expect(wrapper.find('[data-testid="cn-adaptive-base-url-chat_completions"]').exists()).toBe(true)
    expect((wrapper.get('[data-testid="cn-adaptive-base-url-chat_completions"]').element as HTMLInputElement).value).toBe('https://ollama.com/v1')
    // anthropic 端点预设不带 /v1（/v1/v1 静默 404 坑）
    const anthropicUrl = (wrapper.get('[data-testid="cn-adaptive-base-url-anthropic"]').element as HTMLInputElement).value
    expect(anthropicUrl).toBe('https://ollama.com')
    expect(anthropicUrl.includes('/v1')).toBe(false)
    expect((wrapper.get('[data-testid="cn-adaptive-base-url-responses"]').element as HTMLInputElement).value).toBe('https://ollama.com/v1')
  })

  it('submits adaptive ollama_cloud credentials with api_protocol and api_base_urls', async () => {
    const wrapper = mountModal()
    await selectOllamaCloudPlatform(wrapper)
    await wrapper.get('form#create-account-form input[type="text"]').setValue('ollama cloud')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-ollama')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    const credentials = createAccountMock.mock.calls[0]?.[0]?.credentials
    expect(credentials).toMatchObject({
      account_mode: 'ollama_legacy',
      api_protocol: 'adaptive',
      base_url: 'https://ollama.com/v1',
      api_base_urls: {
        chat_completions: 'https://ollama.com/v1',
        anthropic: 'https://ollama.com',
        responses: 'https://ollama.com/v1'
      }
    })
    expect('monthly_credit_usd' in credentials).toBe(false)
    // 默认预填平台已定价模型白名单，对齐后端 validateOllamaCloudAccountModelPricingGate 门禁
    expect(credentials?.model_mapping).toBeDefined()
    expect(Object.keys(credentials?.model_mapping as Record<string, string>).length).toBeGreaterThan(0)
  })

  it('prefills the locked anthropic protocol endpoint without the /v1 suffix', async () => {
    const wrapper = mountModal()
    await selectOllamaCloudPlatform(wrapper)
    await selectButtonByText(wrapper, 'admin.accounts.cnProviders.apiProtocol.anthropic')

    const baseUrlInput = wrapper
      .findAll('form#create-account-form input[type="text"]')
      .map((input) => input.element as HTMLInputElement)
      .find((input) => input.value.startsWith('https://ollama.com'))
    expect(baseUrlInput).toBeDefined()
    expect(baseUrlInput?.value).toBe('https://ollama.com')
    expect(baseUrlInput?.value.includes('/v1')).toBe(false)
  })

  it('submits ollama_credits mode with the monthly credit amount', async () => {
    const wrapper = mountModal()
    await selectOllamaCloudPlatform(wrapper)
    await selectButtonByText(wrapper, 'admin.accounts.ollamaCloud.accountMode.credits')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('ollama credits')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-ollama')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    const credentials = createAccountMock.mock.calls[0]?.[0]?.credentials
    expect(credentials).toMatchObject({
      account_mode: 'ollama_credits',
      api_protocol: 'adaptive',
      monthly_credit_usd: 60
    })
  })

  it('rejects ollama_credits mode without a positive monthly credit', async () => {
    const wrapper = mountModal()
    await selectOllamaCloudPlatform(wrapper)
    await selectButtonByText(wrapper, 'admin.accounts.ollamaCloud.accountMode.credits')
    await wrapper.get('[data-testid="ollama-monthly-credit-usd"]').setValue('0')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('ollama credits')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-ollama')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).not.toHaveBeenCalled()
  })

  it('applies the 300 USD quick preset to the monthly credit input', async () => {
    const wrapper = mountModal()
    await selectOllamaCloudPlatform(wrapper)
    await selectButtonByText(wrapper, 'admin.accounts.ollamaCloud.accountMode.credits')
    await wrapper.get('[data-testid="ollama-credit-preset-300"]').trigger('click')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('ollama credits 300')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-ollama')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    const credentials = createAccountMock.mock.calls[0]?.[0]?.credentials
    expect(credentials).toMatchObject({
      account_mode: 'ollama_credits',
      monthly_credit_usd: 300
    })
  })

  it('submits a locked protocol with the legacy mode and no credit field', async () => {
    const wrapper = mountModal()
    await selectOllamaCloudPlatform(wrapper)
    await selectButtonByText(wrapper, 'admin.accounts.cnProviders.apiProtocol.chatCompletions')
    await wrapper.get('form#create-account-form input[type="text"]').setValue('ollama cc')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-ollama')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    const credentials = createAccountMock.mock.calls[0]?.[0]?.credentials
    expect(credentials).toMatchObject({
      account_mode: 'ollama_legacy',
      api_protocol: 'chat_completions',
      base_url: 'https://ollama.com/v1'
    })
    expect('monthly_credit_usd' in credentials).toBe(false)
    expect('api_base_urls' in credentials).toBe(false)
  })
})

describe('CreateAccountModal OpenAI ignore default service_tier downgrade', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    createAccountMock.mockResolvedValue({ id: 1 })
  })

  it('defaults OpenAI API key default-tier downgrade override to off and omits it from extra', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')

    const toggle = wrapper.get('[data-testid="openai-ignore-default-service-tier-downgrade-toggle"]')
    expect(toggle.attributes('disabled')).toBeDefined()
    expect(toggle.attributes('aria-checked')).toBe('false')
    expect(
      wrapper.find('[data-testid="openai-ignore-default-service-tier-downgrade-custom-base-url-hint"]').exists()
    ).toBe(false)

    await wrapper.get('form#create-account-form input[type="text"]').setValue('Official OpenAI')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-official')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.extra).not.toHaveProperty(
      'openai_ignore_default_service_tier_downgrade'
    )
  })

  it('shows custom Base URL hint and submits openai_ignore_default_service_tier_downgrade when enabled', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')

    await wrapper.get('input[placeholder="https://api.openai.com"]').setValue('http://127.0.0.1:8080/v1')
    expect(
      wrapper.find('[data-testid="openai-ignore-default-service-tier-downgrade-custom-base-url-hint"]').exists()
    ).toBe(true)

    const toggle = wrapper.get('[data-testid="openai-ignore-default-service-tier-downgrade-toggle"]')
    await toggle.trigger('click')
    expect(toggle.attributes('aria-checked')).toBe('true')
    expect(
      wrapper.find('[data-testid="openai-ignore-default-service-tier-downgrade-custom-base-url-hint"]').exists()
    ).toBe(false)

    await wrapper.get('form#create-account-form input[type="text"]').setValue('Codex Relay')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-relay')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(
      createAccountMock.mock.calls[0]?.[0]?.extra?.openai_ignore_default_service_tier_downgrade
    ).toBe(true)
  })

  it('hides default-tier downgrade override for OpenAI OAuth and non-OpenAI platforms and resets on platform switch', async () => {
    const anthropicWrapper = mountModal()
    expect(
      anthropicWrapper.find('[data-testid="openai-ignore-default-service-tier-downgrade-toggle"]').exists()
    ).toBe(false)
    anthropicWrapper.unmount()

    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    expect(
      wrapper.find('[data-testid="openai-ignore-default-service-tier-downgrade-toggle"]').exists()
    ).toBe(false)

    await selectButtonByText(wrapper, 'API Key')
    await wrapper.get('input[placeholder="https://api.openai.com"]').setValue('https://relay.example/v1')
    await wrapper.get('[data-testid="openai-ignore-default-service-tier-downgrade-toggle"]').trigger('click')
    expect(
      wrapper.get('[data-testid="openai-ignore-default-service-tier-downgrade-toggle"]').attributes('aria-checked')
    ).toBe('true')

    await selectButtonByText(wrapper, 'Kimi')
    expect(
      wrapper.find('[data-testid="openai-ignore-default-service-tier-downgrade-toggle"]').exists()
    ).toBe(false)

    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    expect(
      wrapper.get('[data-testid="openai-ignore-default-service-tier-downgrade-toggle"]').attributes('aria-checked')
    ).toBe('false')
  })

  it('resets and omits default-tier downgrade override when switching from OpenAI API Key to OAuth', async () => {
    const wrapper = mountModal()
    await selectButtonByText(wrapper, 'OpenAI')
    await selectButtonByText(wrapper, 'API Key')
    await wrapper.get('input[placeholder="https://api.openai.com"]').setValue('https://relay.example/v1')
    await wrapper.get('[data-testid="openai-ignore-default-service-tier-downgrade-toggle"]').trigger('click')
    expect(
      wrapper.get('[data-testid="openai-ignore-default-service-tier-downgrade-toggle"]').attributes('aria-checked')
    ).toBe('true')

    await selectButtonByText(wrapper, 'OAuth')
    expect(
      wrapper.find('[data-testid="openai-ignore-default-service-tier-downgrade-toggle"]').exists()
    ).toBe(false)

    await selectButtonByText(wrapper, 'API Key')
    expect(
      wrapper.get('[data-testid="openai-ignore-default-service-tier-downgrade-toggle"]').attributes('aria-checked')
    ).toBe('false')

    await wrapper.get('form#create-account-form input[type="text"]').setValue('Reset Check')
    await wrapper.get('form#create-account-form input[type="password"]').setValue('sk-reset')
    await wrapper.get('form#create-account-form').trigger('submit.prevent')
    await flushPromises()

    expect(createAccountMock).toHaveBeenCalledTimes(1)
    expect(createAccountMock.mock.calls[0]?.[0]?.extra).not.toHaveProperty(
      'openai_ignore_default_service_tier_downgrade'
    )
  })
})
