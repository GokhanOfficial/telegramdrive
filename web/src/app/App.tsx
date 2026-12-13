import { QueryClient, QueryClientProvider, useQuery } from "@tanstack/react-query";
import { lazy, Suspense, useEffect, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { BrowserRouter, Navigate, Route, Routes, useLocation } from "react-router";
import { ApiError, onApiError } from "@/api/client";
import { setup } from "@/api/endpoints";
import { Spinner, TooltipProvider } from "@/components/ui/controls";
import { ConflictHost } from "@/features/explorer/ConflictHost";
import { Toaster } from "@/components/ui/toast";
import { applyLocale, isLocale } from "@/i18n";
import { LoginPage } from "@/features/auth/LoginPage";
import { InvitePage } from "@/features/auth/InvitePage";
import { SetupWizard } from "@/features/setup/SetupWizard";
import { Shell } from "./Shell";
import { meKey, setKeyLocked, useKeyLockSync, useMe } from "./session";
import { ExplorerPage } from "@/features/explorer/ExplorerPage";
import { ArchivedPage, HiddenPage, RecentPage, SearchPage, StarredPage } from "@/features/explorer/FlatPages";
import { TrashPage } from "@/features/trash/TrashPage";
import { TransfersPage } from "@/features/transfers/TransfersPage";
import { BrandMark } from "@/components/Brand";

const SettingsPage = lazy(() => import("@/features/settings/SettingsPage"));
const StoragePage = lazy(() => import("@/features/storage/StoragePage"));
const AdminPage = lazy(() => import("@/features/admin/AdminPage"));

function makeClient() {
  return new QueryClient({
    defaultOptions: {
      queries: {
        retry: (count, e) => !(e instanceof ApiError && e.status >= 400 && e.status < 500) && count < 2,
        refetchOnWindowFocus: false,
        staleTime: 15_000,
      },
      mutations: { retry: false },
    },
  });
}

export function FullPageLoader() {
  return (
    <div className="flex h-full flex-col items-center justify-center gap-4 bg-paper">
      <BrandMark className="size-9 opacity-90" />
      <Spinner />
    </div>
  );
}

/** Gate for authenticated routes: setup state first, then the session. */
function RequireAuth({ children }: { children: ReactNode }) {
  const location = useLocation();
  const setupQuery = useQuery({ queryKey: ["setup"], queryFn: setup.status, staleTime: 30_000 });
  const me = useMe();
  useKeyLockSync(me);
  const locale = me.data?.user.locale;
  useEffect(() => {
    if (isLocale(locale)) applyLocale(locale);
  }, [locale]);

  if (setupQuery.isPending || me.isPending) return <FullPageLoader />;
  const step = setupQuery.data?.step;
  if (step === "admin") return <Navigate to="/setup" replace />;
  if (me.isError) {
    const next = location.pathname + location.search;
    return <Navigate to={`/login${next !== "/" ? `?next=${encodeURIComponent(next)}` : ""}`} replace />;
  }
  if (me.data.user.role === "admin" && step === "encryption") return <Navigate to="/setup" replace />;
  return <>{children}</>;
}

function GlobalErrorHooks({ client }: { client: QueryClient }) {
  useEffect(
    () =>
      onApiError((e) => {
        if (e.code === "key_locked") setKeyLocked(true);
        if (e.status === 401 && e.code === "unauthenticated") {
          // Session ended (logout elsewhere, password change): back to sign-in.
          if (client.getQueryData(meKey)) void client.resetQueries({ queryKey: meKey });
        }
      }),
    [client],
  );
  return null;
}

function NotFound() {
  const { t } = useTranslation();
  return (
    <div className="flex h-full flex-col items-center justify-center gap-2 p-8 text-center">
      <p className="text-lg font-semibold">{t("common.notFoundTitle")}</p>
      <p className="text-sm text-ink-2">{t("common.notFoundBody")}</p>
    </div>
  );
}

export function App() {
  const [client] = useState(makeClient);
  return (
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <GlobalErrorHooks client={client} />
        <BrowserRouter>
          <Routes>
            <Route path="/login" element={<LoginPage />} />
            <Route path="/setup" element={<SetupWizard />} />
            <Route path="/invite/:token" element={<InvitePage />} />
            <Route path="/invites/:token" element={<InvitePage />} />
            <Route
              element={
                <RequireAuth>
                  <Shell />
                </RequireAuth>
              }
            >
              <Route index element={<Navigate to="/files" replace />} />
              <Route path="files" element={<ExplorerPage />} />
              <Route path="files/:id" element={<ExplorerPage />} />
              <Route path="recent" element={<RecentPage />} />
              <Route path="starred" element={<StarredPage />} />
              <Route path="archived" element={<ArchivedPage />} />
              <Route path="hidden" element={<HiddenPage />} />
              <Route path="search" element={<SearchPage />} />
              <Route path="trash" element={<TrashPage />} />
              <Route path="transfers" element={<TransfersPage />} />
              <Route
                path="storage"
                element={
                  <Suspense fallback={<FullPageLoader />}>
                    <StoragePage />
                  </Suspense>
                }
              />
              <Route
                path="settings/:tab?"
                element={
                  <Suspense fallback={<FullPageLoader />}>
                    <SettingsPage />
                  </Suspense>
                }
              />
              <Route
                path="admin/:section?"
                element={
                  <Suspense fallback={<FullPageLoader />}>
                    <AdminPage />
                  </Suspense>
                }
              />
              <Route path="*" element={<NotFound />} />
            </Route>
          </Routes>
        </BrowserRouter>
        <Toaster />
        <ConflictHost />
      </TooltipProvider>
    </QueryClientProvider>
  );
}
