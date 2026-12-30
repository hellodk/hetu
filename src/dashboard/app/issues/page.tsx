import { redirect } from 'next/navigation'

export default function IssuesRedirectPage() {
  redirect('/health?tab=triage')
}
