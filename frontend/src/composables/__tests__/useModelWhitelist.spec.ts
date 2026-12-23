import { describe, expect, it, vi } from 'vitest'

vi.mock('@/api/admin/accounts', () => ({
  getAntigravityDefaultModelMapping: vi.fn()
}))

import { BUILTIN_PLATFORM_CATALOG, resetPlatformCatalog, setPlatformCatalog } from '@/constants/platformCatalog'
import {
  buildModelMappingObject,
  claudeModels,
  getModelsByPlatform,
  getPresetMappingsByPlatform,
  splitModelMappingObject
} from '../useModelWhitelist'

describe('useModelWhitelist', () => {
  // 模型 ID 必须与后端 video_catalog.go 的 Ark 常量逐字一致：分辨率由请求参数
  // resolution 决定，不写进 ID，所以列表里不能出现任何 "-480p" 之类的后缀。
  it('ByteDance 模型列表只包含火山方舟真实的 Seedance 视频模型 ID', () => {
    const models = getModelsByPlatform('bytedance')

    expect(models).toEqual([
      'doubao-seedance-1-0-pro-250528',
      'doubao-seedance-1-0-lite-t2v-250428'
    ])
    expect(models.every((model) => model.startsWith('doubao-seedance-1-0-'))).toBe(true)
    expect(models.some((model) => /-\d+(p|k)$/.test(model))).toBe(false)
    expect(models).not.toContain('doubao-pro-256k')
  })

  // 三家聚合视频供应商的模型 ID 原样照搬各家目录（含 / : @），与后端档案逐字一致。
  it('fal 模型列表只含 fal.ai 的视频端点 ID', () => {
    const models = getModelsByPlatform('fal')

    expect(models).toHaveLength(22)
    expect(models).toContain('fal-ai/bytedance/seedance/v1/pro/text-to-video')
    expect(models).toContain('bytedance/seedance-2.0/fast/image-to-video')
    expect(models).toContain('fal-ai/kling-video/v3/pro/image-to-video')
    expect(models).toContain('fal-ai/veo3.1/fast')
    expect(models).toContain('fal-ai/sora-2/text-to-video/pro')
    expect(models).not.toContain('doubao-seedance-1-0-pro-250528')
    expect(new Set(models).size).toBe(models.length)
  })

  it('wavespeed 模型列表只含 WaveSpeed 的视频端点 ID', () => {
    const models = getModelsByPlatform('wavespeed')

    expect(models).toHaveLength(30)
    expect(models).toContain('bytedance/seedance-2.5/text-to-video')
    expect(models).toContain('bytedance/seedance-2.5/text-to-video-turbo')
    expect(models).toContain('kwaivgi/kling-video-o3-pro/text-to-video')
    expect(models).toContain('bytedance/seedance-v1-pro-i2v-1080p')
    expect(models).toContain('kwaivgi/kling-v3.0-std/image-to-video')
    expect(models).toContain('google/veo3.1-fast/text-to-video')
    expect(models).toContain('wavespeed-ai/minimax-h3/image-to-video')
    expect(models).toContain('alibaba/wan-2.6/image-to-video')
    expect(models).not.toContain('fal-ai/veo3.1')
    expect(new Set(models).size).toBe(models.length)
  })

  it('runware 模型列表只含 Runware 的 AIR ID', () => {
    const models = getModelsByPlatform('runware')

    expect(models).toHaveLength(29)
    expect(models).toContain('bytedance:2@1')
    expect(models).toContain('bytedance:seedance@2.0-fast')
    expect(models).toContain('klingai:kling-video@3-4k')
    expect(models).toContain('klingai:6@1')
    expect(models).toContain('google:veo@3.1-lite')
    expect(models).toContain('alibaba:wan@3.0-prime')
    expect(models).toContain('minimax:h3@max-turbo')
    expect(models).toContain('minimax:4@1')
    expect(models.every((model) => /^[a-z]+:[^\s]+@[^\s]+$/.test(model))).toBe(true)
    expect(new Set(models).size).toBe(models.length)
  })

  it('flova 模型列表只含方案 7.1 的六个一期模型', () => {
    const models = getModelsByPlatform('flova')

    expect(models).toEqual([
      'flova/seedance-2.5',
      'flova/seedance-2.0',
      'flova/seedance-2.0-fast',
      'flova/veo-3.1-fast',
      'flova/minimax-h3',
      'flova/kling-3.0-omni'
    ])
    expect(models.every((model) => model.startsWith('flova/'))).toBe(true)
    expect(getModelsByPlatform('runware')).not.toContain('flova/seedance-2.5')
  })

  it('Kimi model options include the API Platform and Coding Plan IDs', () => {
    for (const platform of ['kimi', 'moonshot']) {
      const models = getModelsByPlatform(platform)
      expect(models).toContain('k3.1-pro')
      expect(models).toContain('k3.1-pro-highspeed')
      expect(models).toContain('kimi-k3.1-pro')
      expect(models).toContain('kimi-k3.1-pro-highspeed')
      expect(models).toContain('kimi-k3')
      expect(models).toEqual(expect.arrayContaining([
        'kimi-k2.7-code', 'kimi-k2.7-code-highspeed', 'kimi-k2.6', 'kimi-for-coding-highspeed'
      ]))
      expect(models).not.toContain('k3.1')
    }
  })

  it('lists Zhipu vision models and current GLM-5 models by API ID', () => {
    expect(getModelsByPlatform('zhipu')).toEqual(expect.arrayContaining([
      'glm-4.5v', 'glm-4.6v', 'glm-4.6v-flash', 'glm-4.6v-flashx',
      'glm-5.3-flashx', 'glm-5.3-flashx-legal', 'glm-5.4'
    ]))
  })

  it('lists both MiniMax M4 models with the official capitalization', () => {
    expect(getModelsByPlatform('minimax')).toEqual(expect.arrayContaining([
      'MiniMax-M4', 'MiniMax-M4-Highspeed'
    ]))
  })

  // ollama_cloud 与后端同源静态表（backend/internal/service/ollama_cloud_models.go
  // DefaultOllamaCloudModelIDs()，/v1/models 实测目录）——集合必须与后端一致，
  // 两侧各有测试钉住（对侧：ollama_cloud_models_test.go），改任一侧须同步另一侧。
  const ollamaCloudBackendCatalog = [
    'nemotron-3-super',
    'glm-5.3',
    'gpt-oss:120b',
    'glm-5.3-flash',
    'kimi-k2.6',
    'kimi-k3',
    'deepseek-v4.1-flash',
    'minimax-m2.7',
    'mistral-large-3:675b',
    'glm-5.1',
    'glm-5.2',
    'gpt-oss:20b',
    'qwen3.5:397b',
    'kimi-k2.7-code',
    'nemotron-3-nano:30b',
    'minimax-m3',
    'gemma4:31b',
    'nemotron-3-ultra',
    'deepseek-v4-flash:0731',
    'deepseek-v4-pro:0813'
  ]

  it('ollama_cloud 模型列表与后端 DefaultOllamaCloudModelIDs 同一集合', () => {
    const models = getModelsByPlatform('ollama_cloud')

    expect(models).toEqual(ollamaCloudBackendCatalog)
  })

  it('ollama_cloud 模型列表不是 Claude 列表且不含 claude 模型', () => {
    const models = getModelsByPlatform('ollama_cloud')

    expect(models).not.toBe(claudeModels)
    expect(models).not.toEqual(claudeModels)
    for (const model of models) {
      expect(model).not.toContain('claude')
    }
  })

  it('平台清单中没有内置模型列表的多协议供应商不预填白名单', () => {
    setPlatformCatalog({
      ...BUILTIN_PLATFORM_CATALOG,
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
            modes: [{ mode: 'standard', base_urls: { chat_completions: 'https://api.acme-router.example/v1' } }]
          }
        }
      ]
    })
    try {
      expect(getModelsByPlatform('acme_router')).toEqual([])
      expect(getModelsByPlatform('kimi').length).toBeGreaterThan(0)
      // 非多协议供应商的未知平台维持原有回退。
      expect(getModelsByPlatform('bedrock')).toEqual(getModelsByPlatform('anthropic'))
    } finally {
      resetPlatformCatalog()
    }
  })

  it('openai 模型列表包含 GPT-5.4 官方快照', () => {
    const models = getModelsByPlatform('openai')

    expect(models).toContain('gpt-5.4')
    expect(models).toContain('gpt-5.4-mini')
    expect(models).toContain('gpt-5.4-2026-03-05')
    expect(models).toContain('codex-auto-review')
    expect(models).toContain('gpt-5.6')
    expect(models).toContain('gpt-6')
    expect(models).toContain('gpt-6-astra')
    expect(models).toContain('gpt-6.3-astra')
    expect(models).toContain('gpt-6.2-sol')
    expect(models).toContain('gpt-6.2-astra')
    expect(models).toContain('gpt-6.1-sol')
    expect(models).toContain('gpt-6.1-terra')
    expect(models).toContain('gpt-6-sol')
    expect(models).toContain('gpt-6-luna')
    expect(models).toContain('gpt-image-2.6-flare')
    expect(models).toContain('gpt-image-2.6-sunburst')
  })

  it('openai 预设映射包含 GPT-6 别名和 Astra', () => {
    expect(getPresetMappingsByPlatform('openai')).toEqual(expect.arrayContaining([
      expect.objectContaining({ label: 'GPT-6.3 Astra', from: 'gpt-6.3-astra', to: 'gpt-6.3-astra' }),
      expect.objectContaining({ label: 'GPT-6.2 Sol', from: 'gpt-6.2-sol', to: 'gpt-6.2-sol' }),
      expect.objectContaining({ label: 'GPT-6.2 Astra', from: 'gpt-6.2-astra', to: 'gpt-6.2-astra' }),
      expect.objectContaining({ label: 'GPT-6.1 Sol', from: 'gpt-6.1-sol', to: 'gpt-6.1-sol' }),
      expect.objectContaining({ label: 'GPT-6.1 Terra', from: 'gpt-6.1-terra', to: 'gpt-6.1-terra' }),
      expect.objectContaining({ label: 'GPT-6', from: 'gpt-6', to: 'gpt-6' }),
      expect.objectContaining({ label: 'GPT-6 Astra', from: 'gpt-6-astra', to: 'gpt-6-astra' })
    ]))
  })

  it('openai 模型列表不再暴露已下线的 ChatGPT 登录 Codex 模型', () => {
    const models = getModelsByPlatform('openai')

    expect(models).not.toContain('gpt-5')
    expect(models).not.toContain('gpt-5.1')
    expect(models).not.toContain('gpt-5.1-codex')
    expect(models).not.toContain('gpt-5.1-codex-max')
    expect(models).not.toContain('gpt-5.1-codex-mini')
    expect(models).not.toContain('gpt-5.2-codex')
  })

  it('antigravity 模型列表包含图片模型兼容项', () => {
    const models = getModelsByPlatform('antigravity')

    expect(models).toContain('gemini-2.5-flash-image')
    expect(models).toContain('gemini-3.1-flash-image')
    expect(models).toContain('gemini-3-pro-image')
  })

  it('Claude 模型列表包含新发布的 Claude 模型', () => {
    expect(getModelsByPlatform('claude')).toContain('claude-fable-5-1')
    expect(getModelsByPlatform('antigravity')).toContain('claude-fable-5-1')
    expect(getModelsByPlatform('claude')).toContain('claude-fable-5')
    expect(getModelsByPlatform('antigravity')).toContain('claude-fable-5')
    expect(getModelsByPlatform('claude')).toContain('claude-opus-5-5')
    expect(getModelsByPlatform('antigravity')).not.toContain('claude-opus-5-5')
    expect(getModelsByPlatform('claude')).toContain('claude-sonnet-5-5')
    expect(getModelsByPlatform('antigravity')).not.toContain('claude-sonnet-5-5')
    expect(getModelsByPlatform('claude')).toContain('claude-opus-4-8')
    expect(getModelsByPlatform('antigravity')).toContain('claude-opus-4-8')
  })

  it.each([
    ['claude-fable-5-2', 'Fable 5.2'],
    ['claude-mythos-5-2', 'Mythos 5.2']
  ])('preserves %s in Anthropic whitelists and presets without inventing provider mappings', (model, label) => {
    for (const platform of ['claude', 'anthropic']) {
      const models = getModelsByPlatform(platform)
      expect(models).toContain(model)
      expect(buildModelMappingObject('whitelist', models, [])?.[model]).toBe(model)
      expect(getPresetMappingsByPlatform(platform)).toEqual(expect.arrayContaining([
        expect.objectContaining({ label, from: model, to: model })
      ]))
    }
    expect(getPresetMappingsByPlatform('bedrock')).toEqual(expect.arrayContaining([
      expect.objectContaining({ label, from: model, to: `anthropic.${model}` })
    ]))
    expect(getModelsByPlatform('antigravity')).not.toContain(model)
    expect(getPresetMappingsByPlatform('antigravity').some(mapping => mapping.from === model)).toBe(false)
  })

  it.each([
    ['claude-opus-5-6', 'Opus 5.6', 'global.anthropic.claude-opus-5-6'],
    ['claude-sonnet-5-6', 'Sonnet 5.6', 'global.anthropic.claude-sonnet-5-6']
  ])('preserves %s in Anthropic whitelists and Anthropic/Bedrock presets', (model, label, bedrockModel) => {
    const models = getModelsByPlatform('anthropic')
    expect(buildModelMappingObject('whitelist', models, [])?.[model]).toBe(model)
    expect(getPresetMappingsByPlatform('anthropic')).toContainEqual(
      expect.objectContaining({ label, from: model, to: model })
    )
    expect(getPresetMappingsByPlatform('bedrock')).toContainEqual(
      expect.objectContaining({ label, from: model, to: bedrockModel })
    )
  })

  it('Claude Sonnet 5.5 预设使用各平台的官方模型 ID', () => {
    expect(getPresetMappingsByPlatform('claude')).toEqual(expect.arrayContaining([
      expect.objectContaining({ label: 'Sonnet 5.5', from: 'claude-sonnet-5-5', to: 'claude-sonnet-5-5' })
    ]))
    expect(getPresetMappingsByPlatform('bedrock')).toEqual(expect.arrayContaining([
      expect.objectContaining({ label: 'Sonnet 5.5', from: 'claude-sonnet-5-5', to: 'global.anthropic.claude-sonnet-5-5' })
    ]))
  })

  it('Claude 默认白名单保存后允许 Haiku 5.5，预设使用同一模型 ID', () => {
    const models: string[] = getModelsByPlatform('anthropic')
    const mapping: Record<string, string> | null = buildModelMappingObject('whitelist', models, [])

    expect(mapping?.['claude-haiku-5-5']).toBe('claude-haiku-5-5')
    expect(getPresetMappingsByPlatform('anthropic')).toEqual(expect.arrayContaining([
      expect.objectContaining({ label: 'Haiku 5.5', from: 'claude-haiku-5-5', to: 'claude-haiku-5-5' })
    ]))
  })

  it('xAI 模型列表包含 Grok 4.5 官方模型和别名', () => {
    const models = getModelsByPlatform('grok')

    expect(models).toContain('grok-4.6')
    expect(models).toContain('grok-4.6-latest')
    expect(models).toContain('grok-4.5')
    expect(models).toContain('grok-4.5-latest')
    expect(models).toContain('grok-build-latest')
    expect(models).toContain('grok-imagine-image-2.0')
    expect(models).toContain('grok-imagine-video-1.5')
  })

  it('combined 模式支持 Grok 4.5 官方别名映射', () => {
    const mapping = buildModelMappingObject(
      'combined',
      ['grok-4.5'],
      [
        { from: 'grok-latest', to: 'grok-4.5' },
        { from: 'grok-4.5-latest', to: 'grok-4.5' },
        { from: 'grok-build-latest', to: 'grok-4.5' }
      ]
    )

    expect(mapping).toEqual({
      'grok-4.5': 'grok-4.5',
      'grok-latest': 'grok-4.5',
      'grok-4.5-latest': 'grok-4.5',
      'grok-build-latest': 'grok-4.5'
    })
  })

  it('grok 模型列表包含 Composer 默认项和兼容别名', () => {
    const models = getModelsByPlatform('grok')

    expect(models).toContain('grok-composer-2.5-fast')
    expect(models).not.toContain('grok-composer')
    expect(models).toContain('composer-2.5')
  })

  it('gemini 模型列表包含原生生图模型', () => {
    const models = getModelsByPlatform('gemini')

    expect(models).toContain('gemini-3.1-flash-image')
    expect(models).toContain('gemini-3-pro-image')
    expect(models.indexOf('gemini-3.1-flash-image')).toBeLessThan(models.indexOf('gemini-3-flash'))
    expect(models.indexOf('gemini-3-pro-image')).toBeLessThan(models.indexOf('gemini-3.5-flash'))
  })

  it('gemini 模型列表不含已停用的 2.x 模型与 Antigravity 档位别名', () => {
    const models = getModelsByPlatform('gemini')

    for (const model of ['gemini-2.0-flash', 'gemini-2.5-flash', 'gemini-2.5-pro', 'gemini-2.5-flash-image', 'gemini-3-pro-preview']) {
      expect(models).not.toContain(model)
    }
    for (const model of ['gemini-3.1-pro', 'gemini-3.1-pro-high', 'gemini-3.1-pro-low']) {
      expect(models).not.toContain(model)
    }
    expect(models).toContain('gemini-3.8-flash')
  })

  it('minimax 模型列表包含 Token Plan M3 和 M2.7 模型', () => {
    const models = getModelsByPlatform('minimax')

    expect(models).toContain('MiniMax-M2.7')
    expect(models).toContain('MiniMax-M2.7-highspeed')
    expect(models).toContain('MiniMax-M3')
  })

  it('glm/zhipu 模型列表合并 Coding Plan 与智谱公开模型', () => {
    const expected = [
      'GLM-5.2', 'GLM-5.1', 'GLM-4.7', 'GLM-4.5-air',
      'glm-4', 'glm-4v', 'glm-4-plus', 'glm-4-0520',
      'glm-4-air', 'glm-4-airx', 'glm-4-long', 'glm-4-flash',
      'glm-4v-plus', 'glm-4-32b-0414-128k',
      'glm-4.5', 'glm-4.5-x', 'glm-4.5-air', 'glm-4.5-airx', 'glm-4.5-flash',
      'glm-4.6', 'glm-4.7', 'glm-4.7-flash', 'glm-4.7-flashx',
      'glm-4.5v', 'glm-4.6v', 'glm-4.6v-flash', 'glm-4.6v-flashx',
      'glm-5', 'glm-5-turbo', 'glm-5.1', 'glm-5.2',
      'glm-5.3', 'glm-5.3-flash', 'glm-5.3-flashx', 'glm-5.3-flashx-legal', 'glm-5.4',
      'glm-3-turbo', 'glm-4-alltools',
      'chatglm_turbo', 'chatglm_pro', 'chatglm_std', 'chatglm_lite',
      'cogview-3', 'cogvideo'
    ]

    expect(getModelsByPlatform('glm')).toEqual(expected)
    expect(getModelsByPlatform('zhipu')).toEqual(expected)
  })

  it('kimi 模型列表包含 Moonshot 公开模型与 Coding Plan 型号', () => {
    const models = getModelsByPlatform('kimi')

    expect(models).toEqual([
      'kimi-k3.1-pro', 'kimi-k3.1-pro-highspeed', 'kimi-k3',
      'k3.1-pro', 'k3.1-pro-highspeed',
      'moonshot-v1-8k', 'moonshot-v1-32k', 'moonshot-v1-128k',
      'kimi-latest',
      'kimi-for-coding', 'kimi-for-coding-highspeed',
      'kimi-k2.7-code', 'kimi-k2.7-code-highspeed', 'kimi-k2.6',
      'kimi-k2'
    ])
  })

  it('deepseek 模型列表仅包含 Gateway 默认模型', () => {
    const models = getModelsByPlatform('deepseek')

    expect(models).toEqual(['deepseek-v4-flash', 'deepseek-v4-pro'])
    expect(models).not.toContain('deepseek-chat')
    expect(models).not.toContain('deepseek-reasoner')
  })

  it('windsurf 模型列表包含反代后端支持的官方模型', () => {
    const models = getModelsByPlatform('windsurf')

    expect(models).toEqual(expect.arrayContaining([
      'claude-sonnet-4-6',
      'claude-opus-4-7-xhigh',
      'claude-opus-4-7-max',
      'gpt-5-5-high',
      'gpt-5-5-xhigh-priority',
      'gpt-5-4-high',
      'gemini-3-1-pro-high',
      'swe-1-6'
    ]))
    expect(models).toContain('claude-sonnet-4.6')
    expect(models.indexOf('claude-sonnet-4-6')).toBeLessThan(models.indexOf('claude-sonnet-4.6'))
  })

  it('glm 预设映射 Claude family aliases to GLM models', () => {
    const mappings = getPresetMappingsByPlatform('glm')

    expect(mappings).toEqual(expect.arrayContaining([
      expect.objectContaining({ from: 'claude-sonnet-*', to: 'GLM-5.1' }),
      expect.objectContaining({ from: 'claude-sonnet-4-5', to: 'GLM-5.1' }),
      expect.objectContaining({ from: 'claude-opus-*', to: 'GLM-5.1' }),
      expect.objectContaining({ from: 'claude-opus-4-5', to: 'GLM-5.1' }),
      expect.objectContaining({ from: 'claude-haiku-*', to: 'GLM-4.5-air' }),
      expect.objectContaining({ from: 'claude-haiku-4-5', to: 'GLM-4.5-air' })
    ]))
  })

  it('kimi 预设映射提供 Claude Sonnet aliases 到 kimi-for-coding', () => {
    const mappings = getPresetMappingsByPlatform('kimi')

    expect(mappings).toEqual(expect.arrayContaining([
      expect.objectContaining({ from: 'claude-sonnet-*', to: 'kimi-for-coding' }),
      expect.objectContaining({ from: 'claude-sonnet-4-5', to: 'kimi-for-coding' }),
      expect.objectContaining({ from: 'claude-3-5-sonnet-latest', to: 'kimi-for-coding' }),
      expect.objectContaining({ from: 'kimi-for-coding', to: 'kimi-for-coding' })
    ]))
  })

  it('deepseek 预设映射提供官方兼容 aliases 到 Gateway 默认模型', () => {
    const mappings = getPresetMappingsByPlatform('deepseek')

    expect(mappings).toEqual(expect.arrayContaining([
      expect.objectContaining({ from: 'deepseek-chat', to: 'deepseek-v4-flash' }),
      expect.objectContaining({ from: 'deepseek-v3', to: 'deepseek-v4-flash' }),
      expect.objectContaining({ from: 'deepseek-reasoner', to: 'deepseek-v4-pro' }),
      expect.objectContaining({ from: 'deepseek-r1', to: 'deepseek-v4-pro' }),
      expect.objectContaining({ from: 'deepseek-v4-flash', to: 'deepseek-v4-flash' }),
      expect.objectContaining({ from: 'deepseek-v4-pro', to: 'deepseek-v4-pro' })
    ]))
  })

  it('windsurf 预设映射提供 Claude/OpenAI/Gemini 到官方模型', () => {
    const mappings = getPresetMappingsByPlatform('windsurf')

    expect(mappings).toEqual(expect.arrayContaining([
      expect.objectContaining({ from: 'claude-sonnet-*', to: 'claude-sonnet-4-6' }),
      expect.objectContaining({ from: 'claude-opus-*', to: 'claude-opus-4-7-xhigh' }),
      expect.objectContaining({ from: 'gpt-5.5-high', to: 'gpt-5-5-high' }),
      expect.objectContaining({ from: 'gpt-5.5-xhigh-fast', to: 'gpt-5-5-xhigh-priority' }),
      expect.objectContaining({ from: 'gemini-3.1-pro', to: 'gemini-3-1-pro-high' }),
      expect.objectContaining({ from: 'swe-1.6', to: 'swe-1-6' })
    ]))
  })

  it('antigravity 模型列表会把新的 Gemini 图片模型排在前面', () => {
    const models = getModelsByPlatform('antigravity')

    expect(models.indexOf('gemini-3.1-flash-image')).toBeLessThan(models.indexOf('gemini-2.5-flash'))
    expect(models.indexOf('gemini-2.5-flash-image')).toBeLessThan(models.indexOf('gemini-2.5-flash-lite'))
  })

  it('antigravity 模型列表包含 Gemini 3.1 Pro 通用别名', () => {
    const models = getModelsByPlatform('antigravity')

    expect(models).toContain('gemini-3.1-pro')
  })

  it('Gemini 4 Carbon exposes the official API model without invented aliases', () => {
    const models = getModelsByPlatform('gemini')
    expect(models).toContain('gemini-4-carbon')
    expect(models).not.toContain('gemini-4-carbon-preview')
    expect(getModelsByPlatform('antigravity')).toContain('gemini-4-carbon')
    expect(getPresetMappingsByPlatform('antigravity')).toEqual(expect.arrayContaining([
      expect.objectContaining({ from: 'gemini-4-carbon', to: 'gemini-4-carbon' })
    ]))
    expect(buildModelMappingObject('whitelist', ['gemini-4-carbon'], [])).toEqual({
      'gemini-4-carbon': 'gemini-4-carbon'
    })
  })

  it('Gemini 4 Argon 在 gemini 与 antigravity 平台使用对应真实模型 ID 与预设映射', () => {
    expect(getModelsByPlatform('gemini')).toContain('gemini-4-argon')
    const agModels = getModelsByPlatform('antigravity')
    expect(agModels).not.toContain('gemini-4-argon')
    expect(agModels).toContain('gemini-4-argon-high')
    expect(agModels).toContain('gemini-4-argon-medium')
    expect(agModels).toContain('gemini-4-argon-low')
    expect(getPresetMappingsByPlatform('antigravity')).toEqual(expect.arrayContaining([
      expect.objectContaining({ from: 'gemini-4-argon', to: 'gemini-4-argon-high' }),
      expect.objectContaining({ from: 'gemini-4-argon-high', to: 'gemini-4-argon-high' }),
      expect.objectContaining({ from: 'gemini-4-argon-medium', to: 'gemini-4-argon-medium' }),
      expect.objectContaining({ from: 'gemini-4-argon-low', to: 'gemini-4-argon-low' })
    ]))
  })

  it('whitelist 模式会忽略通配符条目', () => {
    const mapping = buildModelMappingObject('whitelist', ['claude-*', 'gemini-3.1-flash-image'], [])
    expect(mapping).toEqual({
      'gemini-3.1-flash-image': 'gemini-3.1-flash-image'
    })
  })

  it('whitelist 模式会保留 GPT-5.4 官方快照的精确映射', () => {
    const mapping = buildModelMappingObject('whitelist', ['gpt-5.4-2026-03-05'], [])

    expect(mapping).toEqual({
      'gpt-5.4-2026-03-05': 'gpt-5.4-2026-03-05'
    })
  })

  it('whitelist keeps GPT-5.4 mini exact mappings', () => {
    const mapping = buildModelMappingObject('whitelist', ['gpt-5.4-mini'], [])

    expect(mapping).toEqual({
      'gpt-5.4-mini': 'gpt-5.4-mini'
    })
  })

  it('opencode_go 预设映射提供默认模型透传', () => {
    const mappings = getPresetMappingsByPlatform('opencode_go')

    expect(mappings).toEqual(expect.arrayContaining([
      expect.objectContaining({ from: 'opencode/big-pickle', to: 'opencode/big-pickle' }),
      expect.objectContaining({ from: 'opencode/gpt5-nano', to: 'opencode/gpt5-nano' }),
      expect.objectContaining({ from: 'gpt5-nano', to: 'gpt5-nano' })
    ]))
  })

  it('combined 模式会同时保留白名单身份映射和模型映射', () => {
    const mapping = buildModelMappingObject(
      'combined',
      ['gpt-5.4', 'claude-*'],
      [
        { from: 'gpt-latest', to: 'gpt-5.4' },
        { from: 'gpt-5.4', to: 'gpt-5.4-mini' }
      ]
    )

    expect(mapping).toEqual({
      'gpt-5.4': 'gpt-5.4-mini',
      'gpt-latest': 'gpt-5.4'
    })
  })

  it('combined mode retains a mapping when a whitelist entry has the same source', () => {
    expect(buildModelMappingObject('combined', ['gpt-latest'], [{ from: 'gpt-latest', to: 'deepseek-chat' }])).toEqual({
      'gpt-latest': 'deepseek-chat'
    })
  })

  it('split mapping keeps only identity entries in the whitelist after reopening', () => {
    expect(splitModelMappingObject({ 'gpt-latest': 'deepseek-chat', 'gpt-5.4': 'gpt-5.4' })).toEqual({
      allowedModels: ['gpt-5.4'],
      modelMappings: [{ from: 'gpt-latest', to: 'deepseek-chat' }]
    })
  })

  it('splitModelMappingObject 会把身份映射还原成白名单，其余保留为映射', () => {
    const parsed = splitModelMappingObject({
      'gpt-5.4': 'gpt-5.4',
      'gpt-latest': 'gpt-5.4',
      ' ': 'gpt-empty',
      broken: 123
    })

    expect(parsed).toEqual({
      allowedModels: ['gpt-5.4'],
      modelMappings: [{ from: 'gpt-latest', to: 'gpt-5.4' }]
    })
  })
})
