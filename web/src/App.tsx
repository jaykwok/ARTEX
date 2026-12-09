import * as React from "react";

import { BrowserRouter, Navigate, Route, Routes } from "react-router-dom";

import LoginPage from "@/app/(auth)/login/page";
import SetupPage from "@/app/(auth)/setup/page";
import MainLayout from "@/app/(main)/layout";
import NotFound from "@/app/not-found";
import { Toaster } from "@/components/ui/sonner";
import { TooltipProvider } from "@/components/ui/tooltip";
import { PreferencesStoreProvider } from "@/stores/preferences/preferences-provider";

const DashboardPage = React.lazy(() => import("@/app/(main)/dashboard/page"));
const ChatPage = React.lazy(() => import("@/app/(main)/chat/page"));
const TasksPage = React.lazy(() => import("@/app/(main)/function/tasks/page"));
const TaskDetailPage = React.lazy(() => import("@/app/(main)/function/tasks/detail/page"));
const AssetsPage = React.lazy(() => import("@/app/(main)/function/assets/page"));
const FindingsPage = React.lazy(() => import("@/app/(main)/function/findings/page"));
const FindingDetailPage = React.lazy(() => import("@/app/(main)/function/findings/detail/page"));
const CommandsPage = React.lazy(() => import("@/app/(main)/function/commands/page"));
const LLMRecordsPage = React.lazy(() => import("@/app/(main)/function/llm-records/page"));
const SyncPage = React.lazy(() => import("@/app/(main)/function/sync/page"));
const TrafficPage = React.lazy(() => import("@/app/(main)/function/traffic/page"));
const WorkspacePage = React.lazy(() => import("@/app/(main)/function/workspace/page"));
const AgentsPage = React.lazy(() => import("@/app/(main)/system/agents/page"));
const AgentDetailPage = React.lazy(() => import("@/app/(main)/system/agents/detail/page"));
const InterceptPage = React.lazy(() => import("@/app/(main)/system/intercept/page"));
const ApprovalsPage = React.lazy(() => import("@/app/(main)/system/intercept/approvals/page"));
const LLMPage = React.lazy(() => import("@/app/(main)/system/llm/page"));
const LogsPage = React.lazy(() => import("@/app/(main)/system/logs/page"));
const MCPPage = React.lazy(() => import("@/app/(main)/system/mcp/page"));
const NotifyPage = React.lazy(() => import("@/app/(main)/system/notify/page"));
const SettingsPage = React.lazy(() => import("@/app/(main)/system/settings/page"));
const SkillsPage = React.lazy(() => import("@/app/(main)/system/skills/page"));
const ToolsPage = React.lazy(() => import("@/app/(main)/system/tools/page"));

function RouteFallback() {
  return (
    <div className="flex flex-1 items-center justify-center p-8 text-muted-foreground text-sm">
      加载中…
    </div>
  );
}

export function App() {
  return (
    <BrowserRouter>
      <TooltipProvider>
        <PreferencesStoreProvider>
          <React.Suspense fallback={<RouteFallback />}>
            <Routes>
              <Route path="/" element={<Navigate to="/function/tasks" replace />} />
              <Route path="/login" element={<LoginPage />} />
              <Route path="/setup" element={<SetupPage />} />
              <Route element={<MainLayout />}>
                <Route path="/dashboard" element={<DashboardPage />} />
                <Route path="/chat" element={<ChatPage />} />
                <Route path="/function/tasks" element={<TasksPage />} />
                <Route path="/function/tasks/detail" element={<TaskDetailPage />} />
                <Route path="/function/assets" element={<AssetsPage />} />
                <Route path="/function/findings" element={<FindingsPage />} />
                <Route path="/function/findings/detail" element={<FindingDetailPage />} />
                <Route path="/function/commands" element={<CommandsPage />} />
                <Route path="/function/llm-records" element={<LLMRecordsPage />} />
                <Route path="/function/sync" element={<SyncPage />} />
                <Route path="/function/traffic" element={<TrafficPage />} />
                <Route path="/function/workspace" element={<WorkspacePage />} />
                <Route path="/system/agents" element={<AgentsPage />} />
                <Route path="/system/agents/detail" element={<AgentDetailPage />} />
                <Route path="/system/intercept" element={<InterceptPage />} />
                <Route path="/system/intercept/approvals" element={<ApprovalsPage />} />
                <Route path="/system/llm" element={<LLMPage />} />
                <Route path="/system/logs" element={<LogsPage />} />
                <Route path="/system/mcp" element={<MCPPage />} />
                <Route path="/system/notify" element={<NotifyPage />} />
                <Route path="/system/settings" element={<SettingsPage />} />
                <Route path="/system/skills" element={<SkillsPage />} />
                <Route path="/system/tools" element={<ToolsPage />} />
              </Route>
              <Route path="*" element={<NotFound />} />
            </Routes>
          </React.Suspense>
          <Toaster />
        </PreferencesStoreProvider>
      </TooltipProvider>
    </BrowserRouter>
  );
}
