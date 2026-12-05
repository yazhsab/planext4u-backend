import {useState, type ReactNode} from "react";
import {useMutation,useQueryClient} from "@tanstack/react-query";
import {submitOperation,type AdminSession,type AdminOperationInput} from "../api/client";
import {Button} from "./button";

export function allows(session:AdminSession,section:string,action:string):boolean {
  return session.permissions?.some(p=>p.section===section&&p.action===action&&p.allowed) ?? true;
}
export function field(data:FormData,name:string):string {const value=data.get(name);return typeof value==="string"?value.trim():"";}
export function integerField(data:FormData,name:string):number {const text=field(data,name),value=Number(text);if(!/^-?\d+$/.test(text)||!Number.isSafeInteger(value))throw new Error("Enter a whole number within the supported range.");return value;}
export function coordinateField(data:FormData,name:string,limit:number):number|undefined {
 const value=field(data,name);if(!value)return undefined;
 if(!/^-?\d+(\.\d{1,6})?$/.test(value)||Math.abs(Number(value))>limit)throw new Error(`Enter ${name} within its supported range, with at most six decimal places.`);
 return Math.round(Number(value)*1_000_000);
}
export function GovernedForm({session,label,section,permission,build,children}: {session:AdminSession;label:string;section:string;permission:string|string[];build:(data:FormData)=>Omit<AdminOperationInput,"reason">;children:ReactNode}) {
  const client=useQueryClient(),[error,setError]=useState("");
  const mutation=useMutation({mutationFn:(input:AdminOperationInput)=>submitOperation(input,session.csrf_token),onSuccess:()=>{void client.invalidateQueries({queryKey:["operations"]});}});
  const permitted=(Array.isArray(permission)?permission:[permission]).every(p=>allows(session,section,p)),fresh=session.assurance.fresh_auth&&session.assurance.mfa_satisfied;
  return <form className="franchise-form" aria-label={label} onSubmit={event=>{
    event.preventDefault();setError("");if(!permitted||!fresh||mutation.isPending||mutation.isSuccess)return;
    const data=new FormData(event.currentTarget);
    try {mutation.mutate({...build(data),reason:field(data,"reason")});}catch(caught){setError(caught instanceof Error?caught.message:"Check the operation details.");}
  }}>{children}<label>Approval reason<textarea name="reason" required minLength={8} maxLength={500}/></label>
    <Button type="submit" disabled={!permitted||!fresh||mutation.isPending||mutation.isSuccess}>{mutation.isPending?"Submitting…":"Request independent approval"}</Button>
    {!permitted?<p>Your current permissions allow viewing these records.</p>:!fresh?<a href="/login?reauth=mfa">Refresh MFA to request a change</a>:null}
    {error||mutation.error?<p role="alert">{error||(mutation.error instanceof Error?mutation.error.message:"The request could not be submitted.")}</p>:null}
    {mutation.isSuccess?<p role="status">Submitted for independent approval. <a href="/operations">Review pending operations</a>.</p>:null}
  </form>;
}
