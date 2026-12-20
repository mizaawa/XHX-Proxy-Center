/**
 * Admin Raccoon Daily Tasks API endpoints
 * One-click daily activity check-in for all Raccoon accounts + Beijing-time schedule.
 */

import { apiClient } from '../client'

export type RaccoonTaskTrigger = 'manual' | 'scheduled'
export type RaccoonTaskRunStatus = 'running' | 'completed' | 'failed'
export type RaccoonTaskItemStatus = 'pending' | 'running' | 'success' | 'skipped' | 'failed'
export type RaccoonTaskRunFilter = 'active' | 'completed' | 'all'

export interface RaccoonTaskSchedule {
  enabled: boolean
  time: string
}

export interface RaccoonTaskRunItem {
  id: number
  run_id: number
  account_id: number
  account_name: string
  status: RaccoonTaskItemStatus
  message: string
  receipt_id?: string
  started_at?: string | null
  finished_at?: string | null
}

export interface RaccoonTaskRun {
  id: number
  trigger: RaccoonTaskTrigger
  checkin_date: string
  status: RaccoonTaskRunStatus
  total: number
  succeeded: number
  skipped: number
  failed: number
  error_message?: string
  started_at: string
  finished_at?: string | null
  items: RaccoonTaskRunItem[]
}

export interface RaccoonTaskAccountStatus {
  account_id: number
  account_name: string
  checked_in: boolean
  status: string
  message?: string
  receipt_id?: string
  checked_at?: string | null
}

export interface RaccoonTaskSummary {
  total: number
  checked_in: number
  unchecked: number
}

export interface RaccoonTaskOverview {
  date: string
  schedule: RaccoonTaskSchedule
  accounts: RaccoonTaskAccountStatus[]
  summary: RaccoonTaskSummary
  active_run?: RaccoonTaskRun | null
}

export async function getOverview(): Promise<RaccoonTaskOverview> {
  const { data } = await apiClient.get<RaccoonTaskOverview>('/admin/raccoon-tasks/overview')
  return data
}

export async function startRun(): Promise<{ run: RaccoonTaskRun }> {
  const { data } = await apiClient.post<{ run: RaccoonTaskRun }>('/admin/raccoon-tasks/run')
  return data
}

export async function getSchedule(): Promise<RaccoonTaskSchedule> {
  const { data } = await apiClient.get<RaccoonTaskSchedule>('/admin/raccoon-tasks/schedule')
  return data
}

export async function updateSchedule(payload: RaccoonTaskSchedule): Promise<RaccoonTaskSchedule> {
  const { data } = await apiClient.put<RaccoonTaskSchedule>('/admin/raccoon-tasks/schedule', payload)
  return data
}

export async function listRuns(filter: RaccoonTaskRunFilter = 'all', limit = 10): Promise<RaccoonTaskRun[]> {
  const { data } = await apiClient.get<RaccoonTaskRun[]>('/admin/raccoon-tasks/runs', {
    params: { status: filter, limit }
  })
  return data ?? []
}

export const raccoonTasksAPI = {
  getOverview,
  startRun,
  getSchedule,
  updateSchedule,
  listRuns
}

export default raccoonTasksAPI
