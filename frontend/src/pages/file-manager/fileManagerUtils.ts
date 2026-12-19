export type FileSource = "local" | "cloud"

export type StorageKind = "115" | "webdav" | "openlist"

export type CloudStorageRoot = {
  id: string
  name: string
  driver_name?: string
  type: StorageKind
  role?: "admin" | "guest"
  base_url?: string
}

export type ManagedFile = {
  id?: string
  name: string
  path: string
  is_dir: boolean
  size: number
  modified_at: number
}

export type ClipboardState =
  | {
      source: "cloud"
      driverName: string
      storageType: StorageKind
      accountName: string
      sourcePath: string
      files: { id: string; name: string; path: string; is_dir: boolean }[]
    }
  | {
      source: "local"
      root: string
      rootName: string
      sourcePath: string
      files: { name: string; path: string; is_dir: boolean }[]
    }

export type RootResponse = {
  local_roots: { name: string }[]
  accounts_115: { id: string; name: string; role: "admin" | "guest" }[]
  cloud_storages?: CloudStorageRoot[]
}

export type OrganizerTask = {
  name?: string
  enabled?: boolean
  task_type?: "cloud" | "local"
  source_path?: string
  movie_dest_path?: string
  tv_dest_path?: string
  dry_run?: boolean
}

export type RapidTransferStatus = {
  running: boolean
  source_name?: string
  target_name?: string
  total: number
  processed: number
  transferred: number
  existed: number
  failed: number
  message?: string
}

export type FileOperationStatus = {
  id: number
  title: string
  detail: string
  state: "running" | "success" | "error"
  startedAt: number
}

export function formatSize(size: number): string {
  if (!size) return "-"
  const units = ["B", "KB", "MB", "GB", "TB"]
  let value = size
  let index = 0
  while (value >= 1024 && index < units.length - 1) {
    value /= 1024
    index++
  }
  return `${value.toFixed(index === 0 ? 0 : 1)} ${units[index]}`
}

export function parentPath(path: string): string {
  const parts = path.split("/").filter(Boolean)
  return parts.slice(0, -1).join("/")
}
