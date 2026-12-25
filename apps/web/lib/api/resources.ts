import { request } from "@/lib/http";

/** 后端统一响应信封（见 movieclaw_api.schemas.response.ApiResponse） */
interface ApiEnvelope<T> {
  success: boolean;
  code: string;
  message: string;
  data: T;
}

async function unwrap<T>(promise: Promise<ApiEnvelope<T>>): Promise<T> {
  return (await promise).data;
}

/** MovieClaw 后端进程自身的 CPU / 内存占用（GET /system/resources）。 */
export interface ProcessResourcesView {
  /** 占全部 CPU 核心的比例，0-100 */
  cpu_percent: number;
  /** 进程常驻内存（RSS），字节 */
  memory_bytes: number;
  /** 归一化 CPU 百分比时使用的核心数 */
  cores: number;
}

export function fetchProcessResources(init?: RequestInit): Promise<ProcessResourcesView> {
  return unwrap(request<ApiEnvelope<ProcessResourcesView>>("/system/resources", init));
}
