import { redirect } from 'next/navigation'

export default function AnomaliesRedirectPage() {
  redirect('/health?tab=triage')
}
