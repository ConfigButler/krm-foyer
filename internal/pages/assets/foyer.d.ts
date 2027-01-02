// Types of krm-foyer's browser helper, /_foyer/foyer.js, for a page in TypeScript. krm-foyer serves
// this file beside the helper, so the two are of one version. docs/frontend.md says how to use it,
// and the comments in foyer.js say more about each call. A test holds the two together.

/** What /auth/session says of a browser that is signed in. The claims are the issuer's, for showing. */
export interface SignedIn {
  authenticated: true;
  issuer: string;
  subject: string;
  /** Not there when the issuer gives none. */
  email?: string;
  /** Empty when the token has no such claim. */
  displayName: string;
  groups: string[];
  /** Only when the deployment configures one. */
  connector?: string;
  /** A time, as RFC 3339. */
  expiresAt: string;
  /** Whether sessions() and logoutEverywhere() work here. */
  sessionsRecorded: boolean;
  /** The CSRF proof. k8s() and change() send it: a page need not. */
  csrfHeader: string;
  csrfToken: string;
}

export interface SignedOut {
  authenticated: false;
}

export type Session = SignedIn | SignedOut;

/** One of the sessions that are open. Its times are as RFC 3339. */
export interface OpenSession {
  /** It is the one of this browser. */
  current: boolean;
  /** Such as 'Firefox on Linux'. */
  device: string;
  signedInAt: string;
  lastUsedAt: string;
  endsAt: string;
}

/** Another program that uses a token of this person, such as kubectl. Its times are as RFC 3339. */
export interface OpenClient {
  /** The client's ID at the issuer. Empty when the API server does not say. */
  name: string;
  signedInAt: string;
  lastUsedAt: string;
}

/** Where somebody is signed in, this browser first. */
export interface OpenSessions {
  sessions: OpenSession[];
  /** There may be others. */
  more: boolean;
  /** Only when signing out ends tokens at the API server too. Else kubectl goes on after it. */
  clients?: OpenClient[];
}

/** What an answer means. docs/integration.md says what to do about each. */
export type Outcome =
  | 'ok'
  | 'signed-out'
  | 'not-known-here'
  | 'refused'
  | 'missing'
  | 'conflict'
  | 'invalid'
  | 'error';

// Without this, a file of types exports all it has.
export {};

interface Answered {
  status: number;
  /** Of a Kubernetes Status, and otherwise ''. */
  reason: string;
  message: string;
}

/**
 * What k8s() answers. T is what the page expects of a request that succeeds: nothing checks it.
 * object is null for an answer that is not JSON, also with the outcome 'ok'.
 */
export type Answer<T = unknown> =
  | (Answered & { outcome: 'ok'; object: T | null })
  | (Answered & { outcome: Exclude<Outcome, 'ok'>; object: unknown });

export interface K8sOptions {
  /** 'GET' by default. */
  method?: string;
  /** Sent as JSON. */
  body?: unknown;
  /** 'application/json' by default; a patch has one of its own. */
  contentType?: string;
  /** 'application/json' by default. */
  accept?: string;
  /** The request's name in the API server's audit log. */
  auditID?: string;
  /** Needed where krm-foyer serves several clusters, and an error where it serves one. */
  cluster?: string;
}

/** What fetch takes, but for a stream, which could not be sent again. mode is the helper's. */
export interface ChangeInit extends Omit<RequestInit, 'body' | 'mode'> {
  body?: Exclude<BodyInit, ReadableStream> | null;
}

/** What the helper throws when krm-foyer answered something else than what was asked for. */
export interface FoyerError extends Error {
  status: number;
  /** krm-foyer's own, if it was krm-foyer that refused, and otherwise ''. */
  reason: string;
}

/** Who is signed in. The page is for the first person this names. It can throw a FoyerError. */
export function session(): Promise<Session>;

/** The session, or a sign-in that comes back here: then it never resolves. */
export function requireSession(): Promise<SignedIn>;

/** Sends the browser to sign in, and back to returnTo: this page by default. */
export function login(returnTo?: string, params?: Record<string, string>): void;

/** The URL login() goes to, for a link or a QR code. */
export function loginURL(returnTo?: string, params?: Record<string, string>): string;

/** Where this person is signed in. It can throw a FoyerError. */
export function sessions(): Promise<OpenSessions>;

/** Ends the session of this browser, then goes to next. It can throw a FoyerError. */
export function logout(next?: string): Promise<{ confirmed: boolean }>;

/** Ends all sessions of the page's person, then goes to next. It can throw a FoyerError. */
export function logoutEverywhere(next?: string): Promise<{ confirmed: boolean }>;

/**
 * fetch for a change to the application's own backend on this origin, with the CSRF proof. It can
 * throw a FoyerError, when krm-foyer cannot say who is signed in, and a TypeError, as fetch does.
 */
export function change(url: string | URL, init?: ChangeInit): Promise<Response>;

/**
 * fetch for a live view or another read: a 401 without a body unless it is for the page's person. It
 * can throw a FoyerError, when krm-foyer cannot say who is signed in, and what fetch throws.
 */
export function fetchAsMe(url: RequestInfo | URL, init?: RequestInit): Promise<Response>;

/** The URL of path in the Kubernetes API. */
export function apiURL(path: string, options?: { cluster?: string }): string;

/**
 * One request to the Kubernetes API, and what came back. A change can throw a FoyerError, when
 * krm-foyer cannot say who is signed in. A request without an answer throws what fetch throws.
 */
export function k8s<T = unknown>(path: string, options?: K8sOptions): Promise<Answer<T>>;
