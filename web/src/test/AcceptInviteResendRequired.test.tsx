import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { App as AntApp, ConfigProvider } from "antd";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import AcceptInvite from "@/pages/auth/AcceptInvite";
import { api } from "@/api";

vi.mock("@/api", () => ({
  api: {
    invitations: {
      invitationsDetail: vi.fn(),
      acceptCreate: vi.fn(),
      acceptExistingCreate: vi.fn(),
    },
  },
}));

vi.mock("@/stores/theme", () => ({
  useTheme: () => ({ themeMode: "system", resolvedTheme: "light", setThemeMode: vi.fn() }),
}));

const authState = vi.hoisted(() => ({ isAuthenticated: false }));
vi.mock("@/stores/auth", () => ({
  useAuth: () => ({
    isAuthenticated: authState.isAuthenticated,
    user: authState.isAuthenticated ? { id: "user-1", email: "invitee@example.com" } : null,
  }),
}));

const resendText =
  "This invitation link can no longer be used. Ask the person who invited you to resend the invitation.";
const invalidText = "This invitation is invalid or has expired.";

function renderAcceptInvite() {
  return render(
    <QueryClientProvider client={new QueryClient()}>
      <ConfigProvider>
        <AntApp>
          <MemoryRouter initialEntries={["/accept-invite?token=retired-token"]}>
            <AcceptInvite />
          </MemoryRouter>
        </AntApp>
      </ConfigProvider>
    </QueryClientProvider>,
  );
}

// PR #308: once the instance requires email verification, a link that was
// shown to the inviter earlier is rejected with 409 CONFLICT. The invitee must
// be told to ask for a resend, whether signed in or not.
describe("AcceptInvite retired invite link", () => {
  beforeEach(() => {
    vi.mocked(api.invitations.invitationsDetail).mockReset();
  });

  it.each([
    ["signed out", false],
    ["signed in", true],
  ])("asks for a resend when %s", async (_, signedIn) => {
    authState.isAuthenticated = signedIn;
    vi.mocked(api.invitations.invitationsDetail).mockRejectedValue({
      code: "CONFLICT",
      message: "server message",
    });
    renderAcceptInvite();
    expect(await screen.findByText(resendText)).toBeInTheDocument();
    expect(api.invitations.invitationsDetail).toHaveBeenCalledWith("retired-token");
    expect(screen.queryByText(invalidText)).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /create account/i })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Accept with this account" })).not.toBeInTheDocument();
  });

  it("keeps the generic message for an unknown or used link", async () => {
    authState.isAuthenticated = false;
    vi.mocked(api.invitations.invitationsDetail).mockRejectedValue({
      code: "NOT_FOUND",
      message: "Invitation not found or already used",
    });
    renderAcceptInvite();
    expect(await screen.findByText(invalidText)).toBeInTheDocument();
    expect(screen.queryByText(resendText)).not.toBeInTheDocument();
  });
});
