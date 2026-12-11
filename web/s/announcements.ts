export const announcementLimit = 4096;

export function canSendAnnouncement(text: string, running: boolean): boolean {
  return !running && text.length > 0 && text.length <= announcementLimit;
}
