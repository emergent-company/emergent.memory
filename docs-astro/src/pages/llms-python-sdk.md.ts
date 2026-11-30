import type { APIRoute } from 'astro';
import { markdownResponse, readLlms } from '../lib/llms';

export const GET: APIRoute = () => markdownResponse(readLlms('llms-python-sdk'));
