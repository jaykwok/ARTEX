import * as React from "react";
import { EyeIcon, Loader2Icon, RefreshCwIcon, SaveIcon } from "lucide-react";
import { toast } from "sonner";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { api } from "@/lib/api";
import type { LLMProfile } from "@/lib/types";

export function VisionPanel({
  profiles,
  profilesLoading,
  profilesError,
  onReloadProfiles,
  onCreate,
}: {
  profiles: LLMProfile[];
  profilesLoading: boolean;
  profilesError: string;
  onReloadProfiles: () => void;
  onCreate: () => void;
}) {
  const [id, setId] = React.useState("0");
  const [savedId, setSavedId] = React.useState<string | null>(null);
  const [loading, setLoading] = React.useState(true);
  const [saving, setSaving] = React.useState(false);
  const [error, setError] = React.useState("");
  const [revision, setRevision] = React.useState(0);
  // biome-ignore lint/correctness/useExhaustiveDependencies: revision explicitly retries a failed configuration load.
  React.useEffect(() => {
    let active = true;
    setLoading(true);
    setError("");
    api
      .visionConfig()
      .then((value) => {
        if (!Number.isSafeInteger(value.profile_id) || value.profile_id < 0)
          throw new Error("视觉兜底配置返回无效，请重试");
        if (active) {
          setId(String(value.profile_id));
          setSavedId(String(value.profile_id));
        }
      })
      .catch((error: Error) => {
        if (active) setError(error.message);
      })
      .finally(() => {
        if (active) setLoading(false);
      });
    return () => {
      active = false;
    };
  }, [revision]);

  const textOnlyProfiles = React.useMemo(
    () => profiles.filter((profile) => profile.supports_vision === false),
    [profiles],
  );
  const visionCandidates = React.useMemo(
    () => profiles.filter((profile) => profile.supports_vision !== false),
    [profiles],
  );

  const selected = profiles.find((profile) => String(profile.id) === id);
  const missing = id !== "0" && !selected;
  const dirty = savedId !== null && id !== savedId;
  const unavailable = loading || saving || savedId === null || !!error || profilesLoading || !!profilesError;

  async function save() {
    if (unavailable || !dirty || missing) return;
    setSaving(true);
    try {
      await api.saveVisionConfig(Number(id));
      setSavedId(id);
      toast.success(id === "0" ? "已关闭视觉兜底模型" : "视觉兜底配置已保存，纯文本模型下次识图时生效");
    } catch (error) {
      toast.error(error instanceof Error ? error.message : "保存失败，请重试");
    } finally {
      setSaving(false);
    }
  }

  return (
    <div className="grid items-start gap-4 xl:grid-cols-3">
      <Card className="xl:col-span-2">
        <CardHeader>
          <CardTitle className="flex flex-wrap items-center gap-2 text-base">
            <EyeIcon className="size-4 text-muted-foreground" /> 视觉兜底模型（纯文本模型专用）
            {savedId !== null && <Badge variant="secondary">{savedId === "0" ? "默认未启用" : "已启用兜底"}</Badge>}
          </CardTitle>
          <CardDescription>
            现代多模态主模型默认直接读图，无需启用本页；仅当你有已关闭「支持直接读图」的纯文本模型时，才需要在此绑定多模态兜底模型。
          </CardDescription>
        </CardHeader>
        <CardContent className="space-y-5">
          {loading || profilesLoading ? (
            <p role="status" className="flex items-center gap-2 text-sm text-muted-foreground">
              <Loader2Icon className="size-4 animate-spin" /> 正在加载配置…
            </p>
          ) : null}
          {error || profilesError ? (
            <div
              role="alert"
              className="space-y-3 rounded-lg border border-destructive/30 bg-destructive/5 p-3 text-sm"
            >
              <p>{error || profilesError}</p>
              <Button
                variant="outline"
                size="sm"
                onClick={() => {
                  setRevision((v) => v + 1);
                  onReloadProfiles();
                }}
                disabled={loading || profilesLoading}
              >
                <RefreshCwIcon /> 重新加载
              </Button>
            </div>
          ) : null}

          {!loading && !profilesLoading && !error && !profilesError && textOnlyProfiles.length > 0 && savedId === "0" && (
            <div
              role="status"
              className="rounded-lg border border-amber-500/30 bg-amber-500/10 px-3.5 py-2.5 text-amber-700 text-xs leading-relaxed dark:text-amber-300"
            >
              检测到已关闭直接读图的纯文本配置（{textOnlyProfiles.map((p) => p.name).join("、")}
              ）。如需让它们在运行中识别浏览器截图或上传图片，请在下方绑定一个多模态模型作为兜底。
            </div>
          )}

          {!loading && !profilesLoading && !error && !profilesError && textOnlyProfiles.length === 0 && (
            <div className="rounded-lg border border-dashed px-3.5 py-2.5 text-muted-foreground text-xs leading-relaxed">
              当前所有模型配置均已开启直接读图（Read / MCP 截图 / 上传图片均直传主模型），默认保持「不启用」即可。
            </div>
          )}

          <div className="space-y-2">
            <Label htmlFor="vision-profile">纯文本模型视觉兜底</Label>
            <Select value={id} onValueChange={setId} disabled={unavailable}>
              <SelectTrigger id="vision-profile" className="w-full" aria-describedby="vision-profile-help">
                <SelectValue placeholder="选择多模态模型配置" />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="0">不启用（默认）</SelectItem>
                {missing && (
                  <SelectItem value={id} disabled>
                    配置 #{id} 不可用，请重新选择
                  </SelectItem>
                )}
                {selected && selected.supports_vision === false && (
                  <SelectItem value={String(selected.id)}>
                    {selected.name} · {selected.model}（已标为纯文本）
                  </SelectItem>
                )}
                {visionCandidates.map((profile) => (
                  <SelectItem key={profile.id} value={String(profile.id)}>
                    {profile.name} · {profile.model}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <p id="vision-profile-help" className="text-xs leading-relaxed text-muted-foreground">
              仅在当前会话/任务运行在已关闭「支持直接读图」的纯文本配置时才会挂载 <code className="font-mono">analyze_image</code>{" "}
              工具；开启了直接读图的多模态主模型始终直接看图，不会绕道本设置。
            </p>
          </div>
          {!profilesLoading && !profilesError && profiles.length === 0 && (
            <div className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-dashed p-3 text-sm">
              <span>还没有模型配置，先添加一个支持图片输入的模型。</span>
              <Button variant="outline" size="sm" onClick={onCreate}>
                新建模型配置
              </Button>
            </div>
          )}
          <div className="flex flex-wrap items-center gap-3 border-t pt-4">
            <Button size="sm" onClick={save} disabled={unavailable || !dirty || missing}>
              {saving ? <Loader2Icon className="animate-spin" /> : <SaveIcon />} {saving ? "保存中…" : "保存兜底配置"}
            </Button>
            {dirty && (
              <Button variant="ghost" size="sm" disabled={saving} onClick={() => setId(savedId ?? "0")}>
                撤销修改
              </Button>
            )}
            <span role="status" className="text-xs text-muted-foreground">
              {dirty ? "有未保存的修改" : savedId !== null && !error ? "与已保存配置一致" : ""}
            </span>
          </div>
        </CardContent>
      </Card>
      <Card className="gap-3">
        <CardHeader>
          <CardTitle className="text-sm">读图机制说明</CardTitle>
        </CardHeader>
        <CardContent className="space-y-3 text-sm leading-relaxed text-muted-foreground">
          <p>
            <strong>默认直读</strong>：开启「支持直接读图」的模型可直接查看 <code className="font-mono">Read</code> 读取的本地截图、browser
            MCP（StealthCDP）返回图片与对话上传图片，零转述失真。
          </p>
          <p>
            <strong>自动控体积</strong>：支持 PNG / JPEG / GIF（单张最大 5 MiB），自动缩放压缩；会话历史仅保留最近 4
            张原图，更早图片自动退回路径引用防止 Token 膨胀。
          </p>
          <p>
            <strong>纯文本兜底</strong>：仅当模型明确不支持读图（关闭开关）且此处绑定了多模态配置时，才启用{" "}
            <code className="font-mono">analyze_image</code> 工具返回文字分析。
          </p>
        </CardContent>
      </Card>
    </div>
  );
}
