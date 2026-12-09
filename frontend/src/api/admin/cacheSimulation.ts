import { apiClient } from '../client'
export interface CacheSimulation {
  enabled: boolean
  read_min: number
  read_max: number
  write_min: number
  write_max: number
  sync_miss: boolean
  scale_enabled: boolean
  scale_percent: number
  miss_enabled: boolean
  miss_percent: number
}
const url = '/admin/settings/cache-simulation'
export const getCacheSimulation = async () =>
  (await apiClient.get<CacheSimulation>(url)).data
export const saveCacheSimulation = async (v: CacheSimulation) =>
  (await apiClient.put<CacheSimulation>(url, v)).data
