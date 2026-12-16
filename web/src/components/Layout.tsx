import React from "react";
import { Outlet, useNavigate, useLocation, useParams } from "react-router-dom";
import {
  formatContactName,
  formatContactInitials,
  useNameOrder,
} from "@/utils/nameFormat";
import {
  Layout as AntLayout,
  Dropdown,
  Avatar,
  theme,
  Button,
  Tooltip,
  Alert,
} from "antd";
import {
  SettingOutlined,
  TeamOutlined,
  ShareAltOutlined,
  LogoutOutlined,
  UserOutlined,
  CalendarOutlined,
  FileOutlined,
  BarChartOutlined,
  EditOutlined,
  UsergroupAddOutlined,
  BellOutlined,
  ControlOutlined,
  UserSwitchOutlined,
  LockOutlined,
  MailOutlined,
  SunOutlined,
  MoonOutlined,
  DesktopOutlined,
  CheckSquareOutlined,
  DashboardOutlined,
  CrownOutlined,
  CloudServerOutlined,
  LinkOutlined,
  KeyOutlined,
} from "@ant-design/icons";
import type { MenuProps } from "antd";
import { useAuth } from "@/stores/auth";
import { useTheme } from "@/stores/theme";
import type { ThemeMode } from "@/stores/theme";
import { useTranslation } from "react-i18next";
import SearchBar from "@/components/SearchBar";
import LanguageSwitcher from "@/components/LanguageSwitcher";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/api";
import type { GithubComNaibaBondsInternalDtoAccountMembershipResponse as AccountMembership } from "@/api/generated/data-contracts";
import { usePreferencesSync } from "@/hooks/usePreferencesSync";

const { Header, Content } = AntLayout;

export default function Layout() {
  const { user, logout, setExternalToken } = useAuth();
  const queryClient = useQueryClient();
  // Apply the user's saved UI language to i18next so reloading the page
  // doesn't drop you back into browser-detected English.
  usePreferencesSync();
  const navigate = useNavigate();
  const location = useLocation();
  const { id: vaultId } = useParams();
  const { token } = theme.useToken();
  const nameOrder = useNameOrder();
  const { t } = useTranslation();
  const { themeMode, applyThemeMode } = useTheme();
  const themeModeOrder: ThemeMode[] = ["light", "dark", "system"];
  const themeModeIcons: Record<ThemeMode, React.ReactNode> = {
    light: <SunOutlined />,
    dark: <MoonOutlined />,
    system: <DesktopOutlined />,
  };
  const themeModeLabels: Record<ThemeMode, string> = {
    light: t("theme.light"),
    dark: t("theme.dark"),
    system: t("theme.system"),
  };

  const isInVault = !!location.pathname.match(/^\/vaults\/[^/]+(\/|$)/);
  const isGraphPage = /^\/vaults\/[^/]+\/graph\/?$/.test(location.pathname);

  const { data: currentVault } = useQuery({
    queryKey: ["vaults", vaultId],
    queryFn: async () => {
      const res = await api.vaults.vaultsDetail(String(vaultId));
      return res.data;
    },
    enabled: !!vaultId,
  });

  const { data: instanceInfo } = useQuery({
    queryKey: ["instance", "info"],
    queryFn: async () => (await api.instance.infoList()).data,
    staleTime: 6 * 60 * 60 * 1000,
  });
  const { data: accounts } = useQuery({
    queryKey: ["auth", "accounts", user?.id],
    queryFn: async (): Promise<AccountMembership[]> =>
      (await api.auth.accountsList()).data ?? [],
    enabled: !!user,
  });

  // Grouped nav: Core | Content | Management | Activity
  // Groups separated by thin dividers for visual hierarchy
  const vaultNavGroups = vaultId
    ? [
        // Core
        [
          {
            key: `/vaults/${vaultId}`,
            icon: <DashboardOutlined />,
            label: t("nav.dashboard"),
          },
          {
            key: `/vaults/${vaultId}/contacts`,
            icon: <TeamOutlined />,
            label: t("nav.contacts"),
          },
          {
            key: `/vaults/${vaultId}/graph`,
            icon: <ShareAltOutlined />,
            label: t("nav.graph"),
          },
        ],
        // Content
        [
          {
            key: `/vaults/${vaultId}/journals`,
            icon: <EditOutlined />,
            label: t("nav.journal"),
            visible: currentVault?.show_journal_tab,
          },
          {
            key: `/vaults/${vaultId}/groups`,
            icon: <UsergroupAddOutlined />,
            label: t("nav.groups"),
            visible: currentVault?.show_group_tab,
          },
          {
            key: `/vaults/${vaultId}/calendar`,
            icon: <CalendarOutlined />,
            label: t("nav.calendar"),
            visible: currentVault?.show_calendar_tab,
          },
        ],
        // Management
        [
          {
            key: `/vaults/${vaultId}/tasks`,
            icon: <CheckSquareOutlined />,
            label: t("nav.tasks"),
            visible: currentVault?.show_tasks_tab,
          },
          {
            key: `/vaults/${vaultId}/reports`,
            icon: <BarChartOutlined />,
            label: t("nav.reports"),
            visible: currentVault?.show_reports_tab,
          },
          {
            key: `/vaults/${vaultId}/files`,
            icon: <FileOutlined />,
            label: t("nav.files"),
            visible: currentVault?.show_files_tab,
          },
        ],
        // Activity
        [
          {
            key: `/vaults/${vaultId}/reminders`,
            icon: <BellOutlined />,
            label: t("nav.reminders"),
          },
          {
            key: `/vaults/${vaultId}/dav-subscriptions`,
            icon: <CloudServerOutlined />,
            label: t("nav.davSubscriptions"),
            visible: currentVault?.current_user_permission === 100,
          },
          {
            key: `/vaults/${vaultId}/settings`,
            icon: <SettingOutlined />,
            label: t("nav.settings"),
            visible: currentVault?.current_user_permission === 100,
          },
        ],
      ]
        // The duplicated static lists ignored vault visibility; only explicit false hides an entry during loading.
        .map((group) =>
          group.filter(
            (item) => !("visible" in item) || item.visible !== false,
          ),
        )
        .filter((group) => group.length > 0)
    : [];

  const vaultNavItems = vaultNavGroups.flat();

  const activeVaultKey =
    vaultNavItems
      .slice()
      .sort((a, b) => b.key.length - a.key.length)
      .find((item) => location.pathname.startsWith(item.key))?.key ?? "";

  const userMenuItems: MenuProps["items"] = [
    ...(accounts && accounts.length > 1
      ? [
          {
            type: "group" as const,
            label: t("nav.accounts"),
            children: accounts
              .filter((membership) => !!membership.account_id)
              .map((membership) => ({
                key: `account:${membership.account_id}`,
                label: `${t("nav.account")} · ${membership.account_id?.slice(0, 8)}${membership.account_id === user?.account_id ? " ✓" : ""}`,
              })),
          },
          { type: "divider" as const },
        ]
      : []),
    { key: "/settings", icon: <SettingOutlined />, label: t("nav.account") },
    {
      key: "/settings/preferences",
      icon: <ControlOutlined />,
      label: t("nav.preferences"),
    },
    {
      key: "/settings/notifications",
      icon: <BellOutlined />,
      label: t("nav.notifications"),
    },
    ...(user?.is_admin
      ? [
          {
            key: "/settings/personalize",
            icon: <EditOutlined />,
            label: t("nav.personalize"),
          },
        ]
      : []),
    {
      key: "/settings/users",
      icon: <UserSwitchOutlined />,
      label: t("nav.users"),
    },
    { key: "/settings/2fa", icon: <LockOutlined />, label: t("nav.twoFactor") },
    {
      key: "/settings/invitations",
      icon: <MailOutlined />,
      label: t("nav.invitations"),
    },
    {
      key: "/settings/webauthn",
      icon: <LockOutlined />,
      label: t("nav.webauthn"),
    },
    { key: "/settings/oauth", icon: <LinkOutlined />, label: t("nav.oauth") },
    {
      key: "/settings/storage",
      icon: <CloudServerOutlined />,
      label: t("nav.storage"),
    },
    {
      key: "/settings/tokens",
      icon: <KeyOutlined />,
      label: t("nav.api_tokens"),
    },
    ...(user?.is_instance_administrator
      ? [
          { type: "divider" as const },
          {
            key: "/admin/users",
            icon: <CrownOutlined />,
            label: t("nav.admin"),
          },
        ]
      : []),
    { type: "divider" as const },
    {
      key: "logout",
      icon: <LogoutOutlined />,
      label: t("nav.logout"),
      danger: true,
    },
  ];

  const nextThemeMode = () => {
    const idx = themeModeOrder.indexOf(themeMode);
    const next = themeModeOrder[(idx + 1) % themeModeOrder.length];
    applyThemeMode(next);
    api.preferences
      .preferencesUpdate({ theme: next })
      .then(() =>
        queryClient.invalidateQueries({
          queryKey: ["settings", "preferences"],
        }),
      )
      .catch(() =>
        queryClient.invalidateQueries({
          queryKey: ["settings", "preferences"],
        }),
      );
  };

  const initials = user ? formatContactInitials(nameOrder, user) : "";

  return (
    <AntLayout style={{ minHeight: "100vh" }}>
      <div style={{ position: "sticky", top: 0, zIndex: 100 }}>
        <Header
          style={{
            background: token.Layout?.headerBg || token.colorBgContainer,
            borderBottom: isInVault
              ? "none"
              : `1px solid ${token.colorBorderSecondary}`,
            padding: "0 16px",
            display: "flex",
            alignItems: "center",
            justifyContent: "space-between",
            height: 56,
            lineHeight: "56px",
            /* Fix: prevent header from exceeding viewport width on mobile */
            maxWidth: "100vw",
            overflow: "hidden",
          }}
        >
          {/* Left side: breadcrumb + search — allow shrinking on mobile */}
          <div
            style={{
              display: "flex",
              alignItems: "center",
              gap: 8,
              minWidth: 0,
              flex: 1,
            }}
          >
            <div
              style={{
                display: "flex",
                alignItems: "center",
                gap: 4,
                cursor: "pointer",
                userSelect: "none",
                padding: "4px 8px",
                borderRadius: token.borderRadiusSM,
                fontSize: 13,
                transition: "background 0.2s",
                flexShrink: 1,
                minWidth: 0,
              }}
              className="nav-breadcrumb-trigger"
              onClick={() => navigate("/vaults")}
            >
              <span
                style={{
                  fontWeight: 600,
                  color: token.colorText,
                  overflow: "hidden",
                  textOverflow: "ellipsis",
                  whiteSpace: "nowrap",
                  flexShrink: 1,
                  maxWidth: 120,
                }}
              >
                {formatContactName(nameOrder, user ?? {})}
              </span>
              {isInVault && vaultId && (
                <>
                  <span
                    style={{
                      color: token.colorTextQuaternary,
                      fontSize: 11,
                      margin: "0 2px",
                      fontWeight: 400,
                    }}
                  >
                    /
                  </span>
                  <span
                    style={{
                      color: token.colorTextSecondary,
                      fontWeight: 500,
                      overflow: "hidden",
                      textOverflow: "ellipsis",
                      whiteSpace: "nowrap",
                      flex: 1,
                      minWidth: 0,
                      maxWidth: "max-content",
                    }}
                  >
                    {currentVault?.name || t("nav.vault")}
                  </span>
                </>
              )}
            </div>
            <SearchBar />
          </div>

          {/* Right side: actions — hidden on mobile when search is expanded */}
          <div
            style={{
              display: "flex",
              alignItems: "center",
              gap: 8,
              flexShrink: 0,
            }}
          >
            <Tooltip title={themeModeLabels[themeMode]}>
              <Button
                type="text"
                size="small"
                icon={themeModeIcons[themeMode]}
                onClick={nextThemeMode}
              />
            </Tooltip>
            <LanguageSwitcher />
            <Dropdown
              menu={{
                items: userMenuItems,
                onClick: async ({ key }) => {
                  if (key === "logout") {
                    logout();
                    navigate("/login");
                  } else if (key.startsWith("account:")) {
                    const accountID = key.slice("account:".length);
                    if (accountID === user?.account_id) return;
                    try {
                      const response = await api.auth.switchAccountCreate({
                        account_id: accountID,
                      });
                      if (response.data?.token) {
                        setExternalToken(response.data.token);
                        navigate("/vaults");
                      }
                    } catch {
                      navigate("/vaults");
                    }
                  } else {
                    navigate(key);
                  }
                },
              }}
              placement="bottomRight"
            >
              <div
                style={{
                  cursor: "pointer",
                  display: "flex",
                  alignItems: "center",
                  padding: "2px 4px",
                  borderRadius: token.borderRadius,
                }}
              >
                <Avatar
                  size={26}
                  icon={<UserOutlined />}
                  style={{ backgroundColor: token.colorPrimary, fontSize: 12 }}
                >
                  {initials}
                </Avatar>
              </div>
            </Dropdown>
          </div>
        </Header>

        {isInVault && vaultNavItems.length > 0 && (
          <nav
            style={{
              background: token.Layout?.headerBg || token.colorBgContainer,
              borderBottom: `1px solid ${token.colorBorderSecondary}`,
              padding: "0 16px",
              display: "flex",
              alignItems: "center",
              gap: 4,
              height: 52,
              overflowX: "auto",
            }}
          >
            {vaultNavGroups.map((group, groupIdx) => (
              <React.Fragment key={groupIdx}>
                {groupIdx > 0 && (
                  <div
                    className="vault-nav-divider"
                    style={{ background: token.colorBorderSecondary }}
                  />
                )}
                {group.map((item) => {
                  const isActive = item.key === activeVaultKey;
                  return (
                    <div
                      key={item.key}
                      className={`vault-nav-pill${isActive ? " vault-nav-pill--active" : ""}`}
                      style={!isActive ? { color: token.colorText } : undefined}
                      onClick={() => navigate(item.key)}
                    >
                      <span>{item.icon}</span>
                      <span>{item.label}</span>
                    </div>
                  );
                })}
              </React.Fragment>
            ))}
          </nav>
        )}
      </div>

      {instanceInfo?.update_available && instanceInfo.latest_version_url && (
        <Alert
          type="info"
          showIcon
          banner
          closable
          message={
            <span>
              {t("version_update.available", {
                version: instanceInfo.latest_version,
              })}{" "}
              <a
                href={instanceInfo.latest_version_url}
                target="_blank"
                rel="noopener noreferrer"
              >
                {t("version_update.view_release")}
              </a>
            </span>
          }
        />
      )}

      <Content
        style={{
          padding: "24px 16px",
          background: token.colorBgLayout,
          minHeight: 280,
          // Deliberately not `overflow: auto`. Any scrollable ancestor becomes
          // the containing block for position:sticky inside it, so an overflow
          // here silently stops the contact-section nav (and anything else
          // sticky) from sticking to the viewport. Wide content scrolls in its
          // own container instead — and `clip` (which, unlike auto/hidden,
          // creates no scroll container and leaves sticky alone) guarantees
          // that anything without its own container can only be cut at the
          // edge, never widen the document and pan the header off-screen.
          overflowX: "clip",
          minWidth: 0,
        }}
      >
        {/* The relationship graph is a canvas: it uses the whole width. */}
        <div
          style={{
            maxWidth: isGraphPage ? "none" : 1600,
            margin: "0 auto",
          }}
        >
          <Outlet />
        </div>
      </Content>

      <div
        style={{
          textAlign: "center",
          padding: "16px 24px",
          background: token.colorBgLayout,
          color: token.colorTextQuaternary,
          fontSize: 12,
        }}
      >
        © {new Date().getFullYear()}{" "}
        <a
          href="https://github.com/naiba/bonds"
          target="_blank"
          rel="noopener noreferrer"
          style={{ color: token.colorTextTertiary }}
        >
          Bonds
        </a>
        {` ${__APP_VERSION__}`}
        {" by "}
        <a
          href="https://nai.ba"
          target="_blank"
          rel="noopener noreferrer"
          style={{ color: token.colorTextTertiary }}
        >
          naiba
        </a>
      </div>
    </AntLayout>
  );
}
