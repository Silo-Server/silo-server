import { useEffect, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { toast } from "sonner";
import type { AdminSession } from "@/api/types";
import {
  captureAdminPlaybackCommandAuthority,
  sendAdminPlaybackCommand,
  type AdminPlaybackCommandAction,
  type AdminPlaybackCommandRequest,
} from "@/api/v2/adminPlaybackCommands";
import { v2 } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Slider } from "@/components/ui/slider";
import { useT, type Translate } from "@/i18n";
import { displayLanguageName } from "@/lib/languageNames";
import { formatClock, parseClock } from "@/lib/markers";
import { audioTrackLabel, titleOnlyNamesAudioFormat } from "@/lib/mediaFormat";

type RemoteAction = Extract<
  AdminPlaybackCommandAction,
  "seek" | "set_volume" | "set_audio_track" | "set_subtitle_track"
>;

type RemoteValue = Pick<
  AdminPlaybackCommandRequest,
  "positionSeconds" | "volume" | "audioTrackIndex" | "subtitleTrackIndex"
>;

interface TrackOption {
  index: number;
  label: string;
  disabled?: boolean;
}

interface Props {
  session: AdminSession;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  describeFailure: (action: AdminPlaybackCommandAction, error: unknown) => string;
}

function trackLabel(
  t: Translate,
  index: number,
  track: { language?: string; title?: string; codec?: string; profile?: string },
): string {
  const title = track.title && !titleOnlyNamesAudioFormat(track.title) ? track.title : "";
  const language = track.language ? (displayLanguageName(track.language) ?? "") : "";
  const format = track.codec ? audioTrackLabel(track) : "";
  const details = [title, language, format].filter(Boolean).join(" · ");
  const number = t("web.admin.sessions.playback.remote.trackNumber", { number: index + 1 });
  return details ? `${number} · ${details}` : number;
}

/**
 * The session file's tracks at the indexes the track commands send: audio by
 * its position among the file's audio streams, subtitles by the V3 combined
 * index (sidecars, then embedded, then downloaded). Null when the server does
 * not answer, so the dialog falls back to a track number.
 */
function useSessionTracks(session: AdminSession, enabled: boolean) {
  const t = useT();
  const fileId = session.media_file_id;
  return useQuery({
    queryKey: ["admin-session-tracks", fileId],
    enabled: enabled && Boolean(fileId),
    staleTime: 60_000,
    retry: false,
    queryFn: async () => {
      const view = await v2("GET /api/v2/admin/files/{fileId}/playback-tracks", {
        path: { fileId: String(fileId) },
      });
      const audio: TrackOption[] = (view.audio ?? []).map((track) => ({
        index: track.index,
        label: trackLabel(t, track.index, track),
      }));
      const subtitles: TrackOption[] = (view.subtitles ?? []).map((track) => ({
        index: track.index,
        label: trackLabel(t, track.index, { language: track.language, title: track.label }),
        disabled: Boolean(track.unplayable),
      }));
      return { audio, subtitles };
    },
  });
}

export function AdminSessionRemoteControlDialog({
  session,
  open,
  onOpenChange,
  describeFailure,
}: Props) {
  const t = useT();
  const [pending, setPending] = useState<RemoteAction | null>(null);
  const [position, setPosition] = useState("");
  const [volume, setVolume] = useState(100);
  const [audioTrack, setAudioTrack] = useState("");
  const [subtitleTrack, setSubtitleTrack] = useState("-1");
  const tracks = useSessionTracks(session, open);

  useEffect(() => {
    if (!open) return;
    setPosition(formatClock(session.position_seconds));
    setAudioTrack(session.audio_track_index >= 0 ? String(session.audio_track_index) : "");
    // eslint-disable-next-line react-hooks/exhaustive-deps -- opening the dialog seeds the fields from the session as it was then
  }, [open, session.session_id]);

  const positionSeconds = parseClock(position);
  const positionValid =
    positionSeconds !== null &&
    Number.isFinite(positionSeconds) &&
    (session.file_duration == null || positionSeconds <= session.file_duration);
  const audioIndex = audioTrack === "" ? NaN : Number(audioTrack);
  const subtitleIndex = subtitleTrack === "" ? NaN : Number(subtitleTrack);

  async function send(action: RemoteAction, value: RemoteValue) {
    setPending(action);
    try {
      const profileContext = captureAdminPlaybackCommandAuthority();
      const receipt = await sendAdminPlaybackCommand(
        { sessionId: session.session_id, action, ...value },
        profileContext,
      );
      // Only a player answer says the change happened: "rejected" is the
      // player refusing it (often an unsupported control) and "dispatched"
      // means it did not answer in time.
      if (receipt.outcome === "replayed") {
        toast.success(t("web.admin.sessions.playback.toast.remoteReplayed"));
      } else if (receipt.delivery === "acknowledged") {
        toast.success(t("web.admin.sessions.playback.toast.remoteApplied"));
      } else if (receipt.delivery === "rejected") {
        toast.error(t("web.admin.sessions.playback.toast.remoteRejected"));
      } else {
        toast.warning(t("web.admin.sessions.playback.toast.remoteUnconfirmed"));
      }
    } catch (error) {
      toast.error(describeFailure(action, error));
    } finally {
      setPending(null);
    }
  }

  const busy = pending !== null;
  const trackList = tracks.data ?? null;

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{t("web.admin.sessions.playback.remote.title")}</DialogTitle>
          <DialogDescription>
            {t("web.admin.sessions.playback.remote.description", {
              name:
                session.username ||
                t("web.admin.sessions.playback.messageDialog.userFallback", {
                  id: session.user_id,
                }),
            })}
          </DialogDescription>
        </DialogHeader>

        <div className="grid gap-5">
          <div className="grid gap-2">
            <Label htmlFor="admin-remote-position">
              {t("web.admin.sessions.playback.remote.position")}
            </Label>
            <div className="flex gap-2">
              <Input
                id="admin-remote-position"
                dir="ltr"
                inputMode="numeric"
                value={position}
                onChange={(event) => setPosition(event.target.value)}
                placeholder={t("web.admin.sessions.playback.remote.positionPlaceholder")}
                aria-invalid={position !== "" && !positionValid}
              />
              <Button
                variant="outline"
                disabled={busy || !positionValid}
                onClick={() => void send("seek", { positionSeconds: positionSeconds! })}
              >
                {t("web.admin.sessions.playback.remote.seek")}
              </Button>
            </div>
          </div>

          <div className="grid gap-2">
            <Label>{t("web.admin.sessions.playback.remote.volume")}</Label>
            <div className="flex items-center gap-3">
              <Slider
                value={[volume]}
                min={0}
                max={100}
                step={5}
                onValueChange={([next]) => setVolume(next ?? 0)}
                thumbLabels={[t("web.admin.sessions.playback.remote.volume")]}
              />
              <span className="text-muted-foreground w-12 shrink-0 text-end text-sm tabular-nums">
                {t("web.admin.sessions.playback.remote.volumeValue", { percent: volume })}
              </span>
              <Button
                variant="outline"
                disabled={busy}
                onClick={() => void send("set_volume", { volume: volume / 100 })}
              >
                {t("web.admin.sessions.playback.remote.apply")}
              </Button>
            </div>
          </div>

          <div className="grid gap-2">
            <Label htmlFor="admin-remote-audio">
              {t("web.admin.sessions.playback.remote.audioTrack")}
            </Label>
            <div className="flex gap-2">
              {trackList && trackList.audio.length > 0 ? (
                <Select value={audioTrack} onValueChange={setAudioTrack}>
                  <SelectTrigger id="admin-remote-audio" className="min-w-0 flex-1">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {trackList.audio.map((track) => (
                      <SelectItem key={track.index} value={String(track.index)}>
                        {track.label}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              ) : (
                <Input
                  id="admin-remote-audio"
                  type="number"
                  min={1}
                  value={Number.isInteger(audioIndex) ? audioIndex + 1 : ""}
                  onChange={(event) =>
                    setAudioTrack(
                      event.target.value === "" ? "" : String(Number(event.target.value) - 1),
                    )
                  }
                />
              )}
              <Button
                variant="outline"
                disabled={busy || !Number.isInteger(audioIndex) || audioIndex < 0}
                onClick={() => void send("set_audio_track", { audioTrackIndex: audioIndex })}
              >
                {t("web.admin.sessions.playback.remote.apply")}
              </Button>
            </div>
          </div>

          <div className="grid gap-2">
            <Label htmlFor="admin-remote-subtitles">
              {t("web.admin.sessions.playback.remote.subtitleTrack")}
            </Label>
            <div className="flex gap-2">
              {trackList ? (
                <Select value={subtitleTrack} onValueChange={setSubtitleTrack}>
                  <SelectTrigger id="admin-remote-subtitles" className="min-w-0 flex-1">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="-1">
                      {t("web.admin.sessions.playback.remote.subtitleOff")}
                    </SelectItem>
                    {trackList.subtitles.map((track) => (
                      <SelectItem
                        key={track.index}
                        value={String(track.index)}
                        disabled={track.disabled}
                      >
                        {track.label}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              ) : (
                <Input
                  id="admin-remote-subtitles"
                  type="number"
                  min={0}
                  value={subtitleTrack === "" ? "" : subtitleIndex + 1}
                  onChange={(event) =>
                    setSubtitleTrack(
                      event.target.value === "" ? "" : String(Number(event.target.value) - 1),
                    )
                  }
                />
              )}
              <Button
                variant="outline"
                disabled={busy || !Number.isInteger(subtitleIndex) || subtitleIndex < -1}
                onClick={() =>
                  void send("set_subtitle_track", { subtitleTrackIndex: subtitleIndex })
                }
              >
                {t("web.admin.sessions.playback.remote.apply")}
              </Button>
            </div>
            {!trackList && !tracks.isLoading ? (
              <p className="text-muted-foreground text-xs">
                {t("web.admin.sessions.playback.remote.tracksUnavailable")}
              </p>
            ) : null}
          </div>
        </div>
      </DialogContent>
    </Dialog>
  );
}
