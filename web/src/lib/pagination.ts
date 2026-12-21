export function nextPageCursor(page: { nextCursor: string }) {
  return page.nextCursor || undefined;
}
