"""数据访问层（Repository）统一导出。

Repository 模式的意义：把 SQL / ORM 细节收敛在这一层，上层业务只面向
"存取对象"的语义方法（get/list/upsert/delete），未来若更换存储实现或优化查询，
影响范围被限制在本包内。
"""

from __future__ import annotations

from amby_db.repositories.cookie_repo import CookieRepository
from amby_db.repositories.credential_repo import CredentialRepository
from amby_db.repositories.library_file_repo import LibraryFileRepository
from amby_db.repositories.library_repo import LibraryRepository
from amby_db.repositories.media_repo import MediaItemRepository
from amby_db.repositories.member_repo import MemberRepository
from amby_db.repositories.person_repo import PersonCredit, PersonRepository
from amby_db.repositories.profile_repo import ProfileRepository
from amby_db.repositories.scheduled_task_repo import (
    ScheduledTaskRepository,
    TaskRunRepository,
)
from amby_db.repositories.setting_repo import SettingRepository
from amby_db.repositories.subscription_repo import (
    RuleSetRepository,
    SubscriptionRepository,
)
from amby_db.repositories.torrent_repo import (
    TorrentObservation,
    TorrentRepository,
    UpsertStats,
)

__all__ = [
    "CookieRepository",
    "CredentialRepository",
    "LibraryFileRepository",
    "LibraryRepository",
    "MediaItemRepository",
    "MemberRepository",
    "PersonCredit",
    "PersonRepository",
    "ProfileRepository",
    "ScheduledTaskRepository",
    "TaskRunRepository",
    "SettingRepository",
    "RuleSetRepository",
    "SubscriptionRepository",
    "TorrentRepository",
    "TorrentObservation",
    "UpsertStats",
]
