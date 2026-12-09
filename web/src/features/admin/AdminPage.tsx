import { Activity, KeyRound, Radio, SlidersHorizontal, Users, Waypoints } from "lucide-react";
import { useEffect, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { Navigate, NavLink, useParams } from "react-router";
import { useUser } from "@/app/session";
import { cn } from "@/lib/cn";
import { AccountsSection } from "./AccountsSection";
import { ChannelsSection, EncryptionSection, JobsSection, SettingsSection } from "./SystemSections";
import { UsersSection } from "./UsersSection";

const SECTIONS = [
  { key: "users", icon: <Users className="size-4" /> },
  { key: "accounts", icon: <Radio className="size-4" /> },
  { key: "channels", icon: <Waypoints className="size-4" /> },
  { key: "settings", icon: <SlidersHorizontal className="size-4" /> },
  { key: "encryption", icon: <KeyRound className="size-4" /> },
  { key: "jobs", icon: <Activity className="size-4" /> },
] as const;
type SectionKey = (typeof SECTIONS)[number]["key"];

const RENDER: Record<SectionKey, () => ReactNode> = {
  users: () => <UsersSection />,
  accounts: () => <AccountsSection />,
  channels: () => <ChannelsSection />,
  settings: () => <SettingsSection />,
  encryption: () => <EncryptionSection />,
  jobs: () => <JobsSection />,
};

export default function AdminPage() {
  const { t } = useTranslation();
  const user = useUser();
  const { section } = useParams();
  const current = SECTIONS.find((s) => s.key === section)?.key;
  useEffect(() => {
    document.title = `${t("nav.admin")} · TelegramDrive`;
  }, [t]);
  if (user.role !== "admin") return <Navigate to="/files" replace />;
  if (!current) return <Navigate to="/admin/users" replace />;
  return (
    <div className="flex min-h-0 flex-1 flex-col md:flex-row">
      <nav aria-label={t("nav.admin")} className="shrink-0 border-b border-line md:w-52 md:border-r md:border-b-0 md:py-4">
        <h1 className="hidden px-5 pb-3 text-xs font-semibold text-ink-2 md:block">{t("nav.admin")}</h1>
        <ul className="scroll-thin flex gap-1 overflow-x-auto px-3 py-2 md:flex-col md:overflow-visible md:p-0 md:px-2">
          {SECTIONS.map((s) => (
            <li key={s.key} className="shrink-0">
              <NavLink
                to={`/admin/${s.key}`}
                className={({ isActive }) =>
                  cn(
                    "flex h-8 items-center gap-2.5 rounded-lg px-3 text-sm whitespace-nowrap transition-colors",
                    isActive ? "bg-accent-soft font-medium text-accent" : "text-ink-2 hover:bg-hover hover:text-ink",
                  )
                }
              >
                {s.icon}
                {t(`admin.${s.key}`)}
              </NavLink>
            </li>
          ))}
        </ul>
      </nav>
      <div className="scroll-thin min-h-0 flex-1 overflow-y-auto">
        <div key={current} className="anim-fade mx-auto w-full max-w-4xl px-4 pt-5 pb-16 md:px-8">
          {RENDER[current]()}
        </div>
      </div>
    </div>
  );
}
