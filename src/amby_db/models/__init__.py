"""ORM 表模型集中导出。

⚠️ 所有 ``table=True`` 的模型都必须在此导入，原因有二：
1. 只有被导入，模型才会注册到 ``SQLModel.metadata``，Alembic 自动生成迁移、
   以及 create_all 才能感知到这些表。
2. 给上层提供统一的导入入口：``from amby_db.models import SiteCredential``。
"""

from __future__ import annotations

from amby_db.models.agent_session import AgentSession
from amby_db.models.app_setting import AppSetting
from amby_db.models.base import TimestampMixin, utcnow
from amby_db.models.cache_entry import CacheEntry
from amby_db.models.channel_account import ChannelAccount, ChannelAccountStatus
from amby_db.models.collection import Collection, CollectionItem
from amby_db.models.domain_event import DomainEvent, EventConsumer, EventDeadLetter
from amby_db.models.download_file_source import DownloadFileSource
from amby_db.models.download_hint import DownloadHint
from amby_db.models.download_target_pref import DownloadTargetPref
from amby_db.models.downloader_client import ClientType, DownloaderClient
from amby_db.models.drive_account import DriveAccount
from amby_db.models.import_watch import ImportWatch
from amby_db.models.ingest_entry import IngestEntry, IngestStatus
from amby_db.models.jellyfin_device import JellyfinDevice
from amby_db.models.job import (
    ACTIVE_JOB_STATUSES,
    TERMINAL_JOB_STATUSES,
    Job,
    JobEvent,
    JobLock,
    JobResource,
    JobStatus,
)
from amby_db.models.library import Library
from amby_db.models.library_cloud_folder import LibraryCloudFolder
from amby_db.models.library_cloud_sidecar import LibraryCloudSidecar
from amby_db.models.library_dir_snapshot import LibraryDirSnapshot
from amby_db.models.library_duplicate_unit import LibraryDuplicateUnit
from amby_db.models.library_file import FileSource, FileState, LibraryFile
from amby_db.models.library_file_fingerprint import LibraryFileFingerprint
from amby_db.models.library_file_replica import LibraryFileReplica
from amby_db.models.llm_provider import LlmProvider
from amby_db.models.login_device import LoginDevice
from amby_db.models.manual_download_intent import ManualDownloadIntent
from amby_db.models.media_item import MediaItem, MediaSeason, MediaSource
from amby_db.models.media_metadata import MediaEpisode, MediaMetadata
from amby_db.models.media_segment import MediaSegmentState
from amby_db.models.media_share import MediaShare
from amby_db.models.member import Member, MemberLibraryAccess, MemberSiteAccess
from amby_db.models.member_scoped import (
    MemberScopedMixin,
    member_scoped_models,
    register_member_scoped,
)
from amby_db.models.person import MediaItemPerson, Person
from amby_db.models.playback_log import PlaybackLog
from amby_db.models.playback_metric import PlaybackMetric
from amby_db.models.playback_preference import PlaybackPreference
from amby_db.models.playback_state import PlaybackState
from amby_db.models.plugin_callback import PluginCallback
from amby_db.models.plugin_data import PluginData
from amby_db.models.push_download_watch import PushDownloadWatch
from amby_db.models.push_outbox import PushOutbox
from amby_db.models.push_preference import PushPreference
from amby_db.models.ratio_boost_stat import RatioBoostStat
from amby_db.models.ratio_boost_task import BoostTaskState, RatioBoostTask
from amby_db.models.ratio_boost_task_sample import RatioBoostTaskSample
from amby_db.models.reel_event import ReelEvent
from amby_db.models.rule_set import RuleSet
from amby_db.models.scheduled_task import (
    ScheduledTask,
    TaskRun,
    TaskRunStatus,
    TriggerType,
)
from amby_db.models.search_history import SearchHistory
from amby_db.models.site_cookie import SiteCookie
from amby_db.models.site_credential import AuthType, ConfigStatus, SiteCredential
from amby_db.models.site_torrent import (
    SiteSyncCursor,
    SiteTorrent,
    TorrentSource,
)
from amby_db.models.site_torrent_swarm_sample import SiteTorrentSwarmSample
from amby_db.models.site_user_profile import SiteUserProfile
from amby_db.models.smart_subscription import (
    SmartCandidate,
    SmartDecisionRecord,
    SmartMemoryRow,
    SmartProfile,
    SmartSeason,
)
from amby_db.models.strm_probe_state import StrmProbeState
from amby_db.models.subscription import (
    DownloadAttemptStatus,
    Subscription,
    SubscriptionDownloadAttempt,
    SubscriptionFollower,
    SubscriptionStatus,
    WantedItem,
    WantedStatus,
)
from amby_db.models.subscription_activity import ActivityType, SubscriptionActivity
from amby_db.models.subtitle_auto_mute import SubtitleAutoMute
from amby_db.models.system_notice import NoticeSeverity, NoticeStatus, SystemNotice
from amby_db.models.tip import TipEvent, TipRecord
from amby_db.models.watch_record import WatchRecord

__all__ = [
    "TimestampMixin",
    "utcnow",
    "AgentSession",
    "CacheEntry",
    "ChannelAccount",
    "ChannelAccountStatus",
    "DriveAccount",
    "SiteCookie",
    "SiteCredential",
    "AuthType",
    "ConfigStatus",
    "ScheduledTask",
    "TaskRun",
    "TaskRunStatus",
    "TriggerType",
    "AppSetting",
    "ClientType",
    "DomainEvent",
    "DownloadFileSource",
    "DownloadHint",
    "DownloadTargetPref",
    "DownloaderClient",
    "EventConsumer",
    "EventDeadLetter",
    "FileSource",
    "FileState",
    "ImportWatch",
    "IngestEntry",
    "IngestStatus",
    "JellyfinDevice",
    "Job",
    "JobEvent",
    "JobLock",
    "JobResource",
    "JobStatus",
    "ACTIVE_JOB_STATUSES",
    "TERMINAL_JOB_STATUSES",
    "Library",
    "LibraryDirSnapshot",
    "LibraryDuplicateUnit",
    "LibraryFile",
    "LibraryCloudFolder",
    "LibraryCloudSidecar",
    "LibraryFileFingerprint",
    "LibraryFileReplica",
    "LlmProvider",
    "LoginDevice",
    "ManualDownloadIntent",
    "MediaEpisode",
    "MediaItemPerson",
    "MediaItem",
    "MediaSource",
    "MediaMetadata",
    "MediaShare",
    "MemberScopedMixin",
    "member_scoped_models",
    "register_member_scoped",
    "Member",
    "MemberLibraryAccess",
    "MemberSiteAccess",
    "Person",
    "PlaybackLog",
    "PushDownloadWatch",
    "PushOutbox",
    "PushPreference",
    "PlaybackMetric",
    "PlaybackPreference",
    "PlaybackState",
    "WatchRecord",
    "PluginCallback",
    "PluginData",
    "MediaSeason",
    "BoostTaskState",
    "Collection",
    "CollectionItem",
    "RatioBoostStat",
    "RatioBoostTask",
    "RatioBoostTaskSample",
    "MediaSegmentState",
    "ReelEvent",
    "RuleSet",
    "Subscription",
    "SmartMemoryRow",
    "SmartProfile",
    "SmartCandidate",
    "SmartDecisionRecord",
    "SmartSeason",
    "SubscriptionDownloadAttempt",
    "DownloadAttemptStatus",
    "SubscriptionFollower",
    "SubscriptionStatus",
    "WantedItem",
    "WantedStatus",
    "ActivityType",
    "SubscriptionActivity",
    "SubtitleAutoMute",
    "SearchHistory",
    "StrmProbeState",
    "SiteTorrent",
    "SiteTorrentSwarmSample",
    "SiteSyncCursor",
    "TorrentSource",
    "SiteUserProfile",
    "SystemNotice",
    "TipEvent",
    "TipRecord",
    "NoticeSeverity",
    "NoticeStatus",
]
