// Telegram rejects a popup whose title is longer than 64 UTF-16 code units.
const maxPopupTitleLength = 64;

export function fitPopupTitle(title: (name: string) => string, name: string): string {
  const characters = Array.from(name);
  let fitted = title(name);
  while (fitted.length > maxPopupTitleLength && characters.length > 0) {
    characters.pop();
    fitted = title(`${characters.join("")}…`);
  }
  return fitted;
}
