import { Fragment, useEffect, type ReactNode } from "react";

import { ActivityView } from "@/components/activity-view";
import { AgentConversationView } from "@/components/agent-conversation-view";
import { AllCollectionsView } from "@/components/all-collections-view";
import { CollectionGridView } from "@/components/collection-grid-view";
import { DiscoverView } from "@/components/discover-view";
import { DiscoveredPersonDetailView } from "@/components/discovered-person-detail-view";
import { FavoritesView } from "@/components/favorites-view";
import { KindWallView } from "@/components/kind-wall-view";
import { LibraryCollectionDetailView } from "@/components/library-collection-detail-view";
import { LibraryCustomizeView } from "@/components/library-customize-view";
import { LibraryDetailView } from "@/components/library-detail-view";
import { LibraryItemDetailView } from "@/components/library-item-detail-view";
import { LibraryManageView } from "@/components/library-manage-view";
import { LibraryPageBody } from "@/components/library-page";
import { MediaDetailView } from "@/components/media-detail-view";
import { NewTask } from "@/components/new-task";
import { PersonDetailView } from "@/components/person-detail-view";
import { PlayerPage } from "@/components/player/player-page";
import { PluginAppFrame } from "@/components/plugin-app-frame";
import { ReelsView } from "@/components/reels-view";
import { SharePage } from "@/components/share/share-page";
import { SharePlayerPage } from "@/components/share/share-player-page";
import { SubscriptionInspectorView } from "@/components/subscription-inspector-view";
import { SubscriptionWallView } from "@/components/subscription-wall-view";
import { SubscriptionsPage } from "@/components/subscriptions-page";
import { SettingsPanel } from "@/components/settings-view";
import { parseDiscoveryFilters } from "@/lib/discovery-filters";
import { parseUnitSegment } from "@/lib/player/play-links";
import { settingsSections } from "@/lib/mock-data";
import {
  activityPageFromQuery,
  activityScopeFromQuery,
  taskCenterViewFromQuery,
  watchViewFromQuery,
} from "@/lib/task-center";

import AppLayout from "@/app/(app)/layout";
import { MyPageView } from "@/app/(app)/my/my-view";
import HomePage from "@/app/(app)/page";
import SearchPage from "@/app/(app)/search/page";
import SettingsIndexPage from "@/app/(app)/settings/page";
import ActivateLayout from "@/app/activate/layout";
import ActivatePage from "@/app/activate/page";
import HealthPage from "@/app/health/page";
import LoginPage from "@/app/login/page";
import PlayLayout from "@/app/play/layout";
import ReelsLayout from "@/app/reels/layout";
import ShareLayout from "@/app/s/[slug]/layout";
import SetupPage from "@/app/setup/page";

import { navigate, useLocation, useRouter } from "./navigation";

function decodeSegment(value: string): string {
  try {
    return decodeURIComponent(value);
  } catch {
    return value;
  }
}

function queryNumber(value: string | null): number | undefined {
  if (value === null || !/^\d+$/.test(value)) return undefined;
  const parsed = Number(value);
  return Number.isSafeInteger(parsed) ? parsed : undefined;
}

function searchParamsObject(params: URLSearchParams): Record<string, string | string[] | undefined> {
  const out: Record<string, string | string[] | undefined> = {};
  const keys = new Set<string>();
  for (const key of params.keys()) keys.add(key);
  for (const key of keys) {
    const all = params.getAll(key);
    out[key] = all.length > 1 ? all : all[0];
  }
  return out;
}

function Redirect({ to, replace = true }: { to: string; replace?: boolean }) {
  useEffect(() => {
    navigate(to, { replace, scroll: false });
  }, [replace, to]);
  return null;
}

function NotFound() {
  return (
    <div className="flex h-dvh items-center justify-center bg-black text-body text-white/70">
      404 · Not Found
    </div>
  );
}

type RouteLayout = "app" | "play" | "reels" | "share" | "activate" | "none";

interface RouteResult {
  layout: RouteLayout;
  element: ReactNode;
}

function matchRoute(pathname: string, searchParams: URLSearchParams): RouteResult {
  const segs = pathname
    .split("/")
    .filter(Boolean)
    .map(decodeSegment);
  const query = searchParamsObject(searchParams);

  if (segs.length === 0) {
    return { layout: "app", element: <HomePage /> };
  }

  const [first, second, third, fourth, fifth] = segs;

  if (first === "login") return { layout: "none", element: <LoginPage /> };
  if (first === "setup") return { layout: "none", element: <SetupPage /> };
  if (first === "health") return { layout: "none", element: <HealthPage /> };
  if (first === "activate") return { layout: "activate", element: <ActivatePage /> };

  if (first === "play") {
    if (segs.length < 2) return { layout: "none", element: <NotFound /> };
    const mediaItemId = Number(second);
    const unit = parseUnitSegment(segs[2]);
    const startSeconds = queryNumber(searchParams.get("t"));
    return {
      layout: "play",
      element: (
        <PlayerPage
          mediaItemId={mediaItemId}
          season={unit?.season}
          episode={unit?.episode}
          startMsOverride={startSeconds !== undefined ? startSeconds * 1000 : undefined}
          lockedFileId={queryNumber(searchParams.get("file"))}
        />
      ),
    };
  }

  if (first === "reels") {
    return { layout: "reels", element: <ReelsView /> };
  }

  if (first === "s") {
    if (segs.length < 2) return { layout: "none", element: <NotFound /> };
    const slug = second;
    if (segs[2] === "play") {
      const unit = parseUnitSegment(segs[3]);
      const startSeconds = queryNumber(searchParams.get("t"));
      return {
        layout: "share",
        element: (
          <SharePlayerPage
            slug={slug}
            season={unit?.season}
            episode={unit?.episode}
            startMsOverride={startSeconds !== undefined ? startSeconds * 1000 : undefined}
          />
        ),
      };
    }
    return { layout: "share", element: <SharePage slug={slug} /> };
  }

  if (first === "media") {
    if (second === "douban" && third) {
      return {
        layout: "app",
        element: <MediaDetailView key={`douban:${third}`} id={third} source="douban" />,
      };
    }
    if ((second === "movie" || second === "tv") && third) {
      return {
        layout: "app",
        element: (
          <MediaDetailView
            key={`tmdb:${second}:${third}`}
            type={second}
            id={third}
            source="tmdb"
          />
        ),
      };
    }
    return { layout: "app", element: <NotFound /> };
  }

  if (first === "discover") {
    if (second === "movie" && third === "high-score") {
      return {
        layout: "app",
        element: <Redirect to="/discover/movie/collections/douban/movie_high_score" />,
      };
    }
    if (second === "movie" && third === "top250") {
      return {
        layout: "app",
        element: <Redirect to="/discover/movie/collections/douban/movie_top250" />,
      };
    }
    if (second === "people" && third) {
      return {
        layout: "app",
        element: (
          <div className="flex h-full flex-col">
            <DiscoveredPersonDetailView tmdbPersonId={third} />
          </div>
        ),
      };
    }
    if (
      (second === "movie" || second === "tv") &&
      third === "collections" &&
      (fourth === "tmdb" || fourth === "douban") &&
      fifth
    ) {
      return {
        layout: "app",
        element: (
          <div className="flex h-full flex-col">
            <CollectionGridView collectionRef={`${fourth}:${second}:${fifth}`} />
          </div>
        ),
      };
    }
    if (second === "movie" || second === "tv") {
      const source = query.source === "douban" ? "douban" : "tmdb";
      const filters = parseDiscoveryFilters(query);
      return {
        layout: "app",
        element: (
          <div className="flex h-full flex-col">
            <DiscoverView
              key={`${second}:${source}`}
              mediaType={second}
              source={source}
              filters={filters}
              currentYear={new Date().getFullYear()}
            />
          </div>
        ),
      };
    }
    return { layout: "app", element: <NotFound /> };
  }

  if (first === "library") {
    if (segs.length === 1) return { layout: "app", element: <LibraryPageBody /> };
    if (second === "collections") return { layout: "app", element: <AllCollectionsView /> };
    if (second === "customize") return { layout: "app", element: <LibraryCustomizeView /> };
    if (second === "favorites") return { layout: "app", element: <FavoritesView /> };
    if (second === "manage") return { layout: "app", element: <LibraryManageView /> };
    if (second === "kind" && (third === "movie" || third === "tv" || third === "video")) {
      const g = searchParams.get("g");
      const genre = g !== null && /^\d+$/.test(g) ? Number(g) : undefined;
      return {
        layout: "app",
        element: <KindWallView key={genre ?? "all"} kind={third} genre={genre} />,
      };
    }
    if (second === "c" && third) {
      return {
        layout: "app",
        element: (
          <div className="flex h-full flex-col">
            <LibraryCollectionDetailView libraryId={null} collectionId={Number(third)} />
          </div>
        ),
      };
    }
    if (second) {
      const libraryId = Number(second);
      if (segs.length === 2) {
        return {
          layout: "app",
          element: (
            <div className="flex h-full flex-col">
              <LibraryDetailView libraryId={libraryId} />
            </div>
          ),
        };
      }
      if (third === "c" && fourth) {
        return {
          layout: "app",
          element: (
            <div className="flex h-full flex-col">
              <LibraryCollectionDetailView libraryId={libraryId} collectionId={Number(fourth)} />
            </div>
          ),
        };
      }
      if (third === "item" && fourth) {
        return {
          layout: "app",
          element: (
            <div className="flex h-full flex-col">
              <LibraryItemDetailView
                libraryId={libraryId}
                mediaItemId={Number(fourth)}
                returnTo={searchParams.get("returnTo") ?? undefined}
                fromRecent={searchParams.get("from") === "recent"}
                initialSeason={queryNumber(searchParams.get("season"))}
                initialEpisode={queryNumber(searchParams.get("episode"))}
              />
            </div>
          ),
        };
      }
    }
    return { layout: "app", element: <NotFound /> };
  }

  if (first === "people" && second) {
    return { layout: "app", element: <PersonDetailView tmdbPersonId={second} /> };
  }

  if (first === "sessions" && second) {
    return {
      layout: "app",
      element: <AgentConversationView key={second} conversationId={second} />,
    };
  }

  if (first === "apps" && second) {
    return { layout: "app", element: <PluginAppFrame appId={second} /> };
  }

  if (first === "settings") {
    if (segs.length === 1) return { layout: "app", element: <SettingsIndexPage /> };
    if (second === "search") {
      return { layout: "app", element: <Redirect to="/settings/sites" /> };
    }
    if (second === "about") {
      return { layout: "app", element: <Redirect to="/settings/app" /> };
    }
    if (second === "app") {
      const tab = searchParams.get("tab");
      if (tab === "remote") {
        return { layout: "app", element: <Redirect to="/settings/playback" /> };
      }
      if (tab === "plugins") {
        return { layout: "app", element: <Redirect to="/settings/plugins?tab=builtin" /> };
      }
      if (tab === "extensions") {
        return { layout: "app", element: <Redirect to="/settings/plugins" /> };
      }
    }
    if (second === "devices") {
      const code = searchParams.get("code");
      if (code) {
        return {
          layout: "app",
          element: <Redirect to={`/activate?code=${encodeURIComponent(code)}`} />,
        };
      }
    }
    if (second && settingsSections.some((section) => section.id === second)) {
      if (third) {
        // 与 Next 的 /settings/[section]/[item] 对齐：目前只有插件详情
        if (second !== "plugins") return { layout: "app", element: <NotFound /> };
        return { layout: "app", element: <SettingsPanel active={second} item={third} /> };
      }
      return { layout: "app", element: <SettingsPanel active={second} /> };
    }
    return { layout: "app", element: <NotFound /> };
  }

  if (first === "subscriptions") {
    if (segs.length === 1) {
      return {
        layout: "app",
        element: (
          <div className="flex h-full flex-col">
            <SubscriptionsPage />
          </div>
        ),
      };
    }
    if (second === "wall" && (third === "movie" || third === "tv")) {
      return {
        layout: "app",
        element: (
          <div className="flex h-full flex-col">
            <SubscriptionWallView kind={third} />
          </div>
        ),
      };
    }
    if (second) {
      return {
        layout: "app",
        element: (
          <div className="flex h-full flex-col">
            <SubscriptionInspectorView
              id={Number(second)}
              autoOpenUpgradeRun={searchParams.get("upgrade-run") === "1"}
            />
          </div>
        ),
      };
    }
  }

  if (first === "activity") {
    const view = searchParams.get("view");
    return {
      layout: "app",
      element: (
        <ActivityView
          initialScope={activityScopeFromQuery(view ?? undefined)}
          initialView={taskCenterViewFromQuery(view ?? undefined)}
          initialWatchView={watchViewFromQuery(view ?? undefined)}
          page={activityPageFromQuery(view ?? undefined)}
        />
      ),
    };
  }

  if (first === "tasks") {
    const suffix = searchParams.toString();
    return {
      layout: "app",
      element: <Redirect to={`/activity${suffix ? `?${suffix}` : ""}`} />,
    };
  }

  if (first === "new") {
    return { layout: "app", element: <NewTask /> };
  }

  if (first === "my") {
    return { layout: "app", element: <MyPageView /> };
  }

  if (first === "search") {
    return { layout: "app", element: <SearchPage /> };
  }

  return { layout: "none", element: <NotFound /> };
}

function RouteLayoutWrapper({
  layout,
  children,
}: {
  layout: RouteLayout;
  children: ReactNode;
}) {
  switch (layout) {
    case "app":
      return <AppLayout>{children}</AppLayout>;
    case "play":
      return <PlayLayout>{children}</PlayLayout>;
    case "reels":
      return <ReelsLayout>{children}</ReelsLayout>;
    case "share":
      return <ShareLayout>{children}</ShareLayout>;
    case "activate":
      return <ActivateLayout>{children}</ActivateLayout>;
    default:
      return <>{children}</>;
  }
}

export function StaticApp() {
  const location = useLocation();
  const pathname = location.pathname === "/" ? "/" : location.pathname.replace(/\/+$/, "") || "/";
  const searchParams = new URLSearchParams(location.search);
  const route = matchRoute(pathname, searchParams);
  return (
    <RouteLayoutWrapper layout={route.layout}>
      <Fragment key={pathname}>{route.element}</Fragment>
    </RouteLayoutWrapper>
  );
}
