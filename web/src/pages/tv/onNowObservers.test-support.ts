/**
 * An IntersectionObserver the test drives: nothing is near the screen until
 * the test says so, as on a page far longer than the window.
 */
export class FakeObserver {
  static all: FakeObserver[] = [];
  readonly watched = new Set<Element>();
  constructor(private readonly callback: IntersectionObserverCallback) {
    FakeObserver.all.push(this);
  }
  observe(element: Element) {
    this.watched.add(element);
  }
  unobserve(element: Element) {
    this.watched.delete(element);
  }
  disconnect() {
    this.watched.clear();
  }
  takeRecords() {
    return [];
  }
  /** Says `element` came near the screen to every observer watching it. */
  static bringNear(element: Element) {
    FakeObserver.tell(element, true);
  }
  /** Says `element` left the screen. */
  static takeAway(element: Element) {
    FakeObserver.tell(element, false);
  }
  private static tell(element: Element, isIntersecting: boolean) {
    for (const observer of FakeObserver.all) {
      if (!observer.watched.has(element)) continue;
      observer.callback(
        [{ target: element, isIntersecting } as IntersectionObserverEntry],
        observer as unknown as IntersectionObserver,
      );
    }
  }
}

/**
 * An IntersectionObserver on a page whose end stays on screen: it says so for
 * each element as soon as it is watched, as a browser does, and again every
 * moment after (harsher than a browser, which says it again on a change).
 */
export class StickyObserver {
  private readonly timers: ReturnType<typeof setInterval>[] = [];
  constructor(private readonly callback: IntersectionObserverCallback) {}
  observe(element: Element) {
    this.timers.push(
      setInterval(() => {
        this.callback(
          [{ target: element, isIntersecting: true } as IntersectionObserverEntry],
          this as unknown as IntersectionObserver,
        );
      }, 20),
    );
  }
  unobserve() {}
  disconnect() {
    for (const timer of this.timers) clearInterval(timer);
  }
  takeRecords() {
    return [];
  }
}
