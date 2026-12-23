import { describe, expect, it } from 'vitest'
import { listRowsFor } from '@/components/plaza/plazaPricingRows'
import { aggregateByPlatformModel } from '@/composables/useModelAggregation'
import type { UserAvailableChannel, UserMediaTierPrice } from '@/api/channels'

function imageModel(tiers: UserMediaTierPrice[], perRequest: number | null) {
  const channels = [{
    name: 'public',
    description: '',
    platforms: [{
      platform: 'openai',
      groups: [{ id: 1, name: 'g', platform: 'openai', rate_multiplier: 1 }],
      supported_models: [{
        name: 'doubao-seedream-5-0-pro',
        platform: 'openai',
        pricing: {
          billing_mode: perRequest == null ? 'token' : 'image',
          input_price: null,
          output_price: null,
          cache_write_price: null,
          cache_read_price: null,
          image_input_price: null,
          image_output_price: null,
          per_request_price: perRequest,
          intervals: [],
          image_tier_prices: tiers
        }
      }]
    }]
  }] as unknown as UserAvailableChannel[]
  return aggregateByPlatformModel(channels)[0].models[0]
}

const TIERS = [{ tier: '1K', price: 0.3 }, { tier: '2K', price: 0.5 }, { tier: '4K', price: 0.5 }]

describe('listRowsFor image models', () => {
  it('shows every tier when only tier prices are configured', () => {
    const model = imageModel(TIERS, null)
    expect(model.billingKind).toBe('image')
    expect(listRowsFor(model).map((row) => row.key)).toEqual(['image1K', 'image2K', 'image4K'])
  })

  it('does not repeat the default per-image price next to the tiers', () => {
    expect(listRowsFor(imageModel(TIERS, 0.2)).map((row) => row.key)).toEqual(['image1K', 'image2K', 'image4K'])
  })

  it('falls back to the default price when no tier is available', () => {
    expect(listRowsFor(imageModel([], 0.2)).map((row) => row.key)).toEqual(['perRequest'])
  })
})
