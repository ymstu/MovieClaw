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

/**
 * IM 推送开关（管理员）：订阅开始下载 / 入库完成时通过 IM 通道推送。
 * 旧版 App 兼容接口，读写的是管理员推送偏好里的对应事件开关。
 */
export interface ChannelPushConfig {
  /** 订阅开始下载时推送 */
  push_dispatch: boolean;
  /** 入库完成时推送 */
  push_imported: boolean;
}

export function getChannelPushConfig(): Promise<ChannelPushConfig> {
  return unwrap(request<ApiEnvelope<ChannelPushConfig>>("/channels/im/push-config"));
}

export function updateChannelPushConfig(config: ChannelPushConfig): Promise<ChannelPushConfig> {
  return unwrap(
    request<ApiEnvelope<ChannelPushConfig>>("/channels/im/push-config", {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(config),
    }),
  );
}
