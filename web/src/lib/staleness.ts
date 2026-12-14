export type StalePlan = {
  configId: string
  name: string
  databaseId: string
  databaseName: string
  lastSuccessAt?: string
  thresholdSeconds: number
  since?: string
  overdueSeconds: number
}
